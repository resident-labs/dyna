package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/resident-labs/dyna/box/agent"
	"github.com/resident-labs/dyna/box/mcpfs"
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

// mcpfsCommand manages the host-side dyna-mcpfs.service daemon and per-box scope registrations.
func mcpfsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "mcpfs", Hidden: true}
	var control, sockets string
	mount := &cobra.Command{Use: "mount", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		d := mcpfs.NewDaemon(mcpfs.DaemonConfig{
			ControlSocket: control,
			SocketsDir:    sockets,
		})
		return d.Serve(ctx)
	}}
	mount.Flags().StringVar(&control, "control", "", "Host-only control Unix socket path")
	mount.Flags().StringVar(&sockets, "sockets", "", "Host directory for per-box isolated folders")

	var regControl, regScope string
	register := &cobra.Command{Use: "register", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		sock, err := mcpfs.Register(cmd.Context(), regControl, regScope)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), sock)
		return err
	}}
	register.Flags().StringVar(&regControl, "control", "", "Host-only control Unix socket path")
	register.Flags().StringVar(&regScope, "scope", "", "Box scope ID to register")

	var unregControl, unregScope string
	unregister := &cobra.Command{Use: "unregister", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return mcpfs.Unregister(cmd.Context(), unregControl, unregScope)
	}}
	unregister.Flags().StringVar(&unregControl, "control", "", "Host-only control Unix socket path")
	unregister.Flags().StringVar(&unregScope, "scope", "", "Box scope ID to unregister")

	var healthControl string
	health := &cobra.Command{Use: "health", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return mcpfs.Health(cmd.Context(), healthControl)
	}}
	health.Flags().StringVar(&healthControl, "control", "", "Host-only control Unix socket path")

	cmd.AddCommand(mount, health, register, unregister)
	return cmd
}

func postBoxMCP(ctx context.Context, client *socketClient, path string, reqBody any, out any) error {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna"+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		problem := contract.ReadError(resp.Body)
		if problem.Message != "" {
			return fmt.Errorf("%s", problem.Message)
		}
		return fmt.Errorf("mcp request failed: %s", resp.Status)
	}
	// Base64-encoded 16 MiB FUSE resource responses reach ~21.4 MiB JSON; cap at 24 MiB and fail explicitly on overflow.
	const maxBoxMCPResponse = 24 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBoxMCPResponse+1))
	if err != nil {
		return err
	}
	if len(data) > maxBoxMCPResponse {
		return fmt.Errorf("mcp response exceeds %d byte limit", maxBoxMCPResponse)
	}
	return json.Unmarshal(data, out)
}

// formatMCPToolResult selects tool output matching openai/mcpfs:
//  1. If structuredContent is present (even explicit JSON null), print it as JSON + newline.
//  2. Else if content is a single unannotated text block, print its text verbatim with no added newline.
//  3. Else if content is present, print the JSON content array + newline.
//  4. Otherwise print the raw JSON result + newline.
func formatMCPToolResult(raw json.RawMessage, pretty bool) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}\n")
	}
	formatJSON := func(data []byte) []byte {
		var buf bytes.Buffer
		if pretty {
			if err := json.Indent(&buf, data, "", "  "); err != nil {
				buf.Write(data)
			}
		} else {
			if err := json.Compact(&buf, data); err != nil {
				buf.Write(data)
			}
		}
		buf.WriteByte('\n')
		return buf.Bytes()
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return formatJSON(trimmed)
	}
	if structured, hasStructured := obj["structuredContent"]; hasStructured {
		return formatJSON(bytes.TrimSpace(structured))
	}
	if contentRaw, hasContent := obj["content"]; hasContent {
		var blocks []json.RawMessage
		if err := json.Unmarshal(contentRaw, &blocks); err == nil {
			if len(blocks) == 1 {
				if text, ok := singleUnannotatedText(blocks[0]); ok {
					return []byte(text)
				}
			}
			return formatJSON(bytes.TrimSpace(contentRaw))
		}
	}
	return formatJSON(trimmed)
}

func singleUnannotatedText(raw json.RawMessage) (string, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", false
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil || kind != "text" {
		return "", false
	}
	textRaw, ok := fields["text"]
	if !ok {
		return "", false
	}
	var text string
	if err := json.Unmarshal(textRaw, &text); err != nil {
		return "", false
	}
	for k, v := range fields {
		if k == "type" || k == "text" {
			continue
		}
		if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return "", false
		}
	}
	return text, true
}

func mcpInvokeCommand(get func() *socketClient) *cobra.Command {
	return &cobra.Command{
		Use:                "invoke --server SERVER --tool TOOL [--pretty] [JSON|-|--fields ...]",
		Short:              "Invoke a tool on an authorized room MCP server inside this box",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			inv, err := mcpfs.ParseInvoke(args, cmd.InOrStdin())
			if err != nil {
				cmd.SilenceErrors = true
				fmt.Fprintln(cmd.ErrOrStderr(), err.Error())
				return commandExit(2)
			}
			if inv.Server == agent.BuiltinMCPServer && inv.Tool == agent.BuiltinWebSearchTool && inv.Binding == "" {
				var req contract.WebSearchRequest
				dec := json.NewDecoder(bytes.NewReader(inv.Arguments))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					return err
				}
				resp, err := call[contract.WebSearchRequest, contract.WebSearchResponse](cmd.Context(), get(), contract.MethodWebSearch, req)
				if err != nil {
					return err
				}
				raw, err := json.Marshal(resp)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(formatMCPToolResult(raw, inv.Pretty))
				return err
			}
			var out contract.MCPInvokeResponse
			if err := postBoxMCP(cmd.Context(), get(), contract.MCPInvokePath, contract.MCPInvokeRequest{
				Server:    inv.Server,
				Tool:      inv.Tool,
				Binding:   inv.Binding,
				Arguments: inv.Arguments,
			}, &out); err != nil {
				return err
			}
			formatted := formatMCPToolResult(out.Result, inv.Pretty)
			if out.IsError {
				if len(formatted) == 0 {
					formatted = []byte("tool returned an error\n")
				}
				if _, err := cmd.ErrOrStderr().Write(formatted); err != nil {
					return err
				}
				cmd.SilenceErrors = true
				return commandExit(1)
			}
			_, err = cmd.OutOrStdout().Write(formatted)
			return err
		},
	}
}

func mcpReadCommand(get func() *socketClient) *cobra.Command {
	var server, uri string
	cmd := &cobra.Command{
		Use:   "read [SERVER URI]",
		Short: "Read a resource or skill URI from an authorized room MCP server (including root-only servers for root)",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 2 {
				if server == "" {
					server = args[0]
				}
				if uri == "" {
					uri = args[1]
				}
			} else if len(args) == 1 {
				return fmt.Errorf("expected SERVER URI or --server SERVER --uri URI")
			}
			if server == "" || uri == "" {
				return fmt.Errorf("server and uri are required")
			}
			var out contract.MCPReadResponse
			if err := postBoxMCP(cmd.Context(), get(), contract.MCPReadPath, contract.MCPReadRequest{
				Server: server,
				URI:    uri,
			}, &out); err != nil {
				return err
			}
			_, err := cmd.OutOrStdout().Write(out.Data)
			return err
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "Authorized MCP server name")
	cmd.Flags().StringVar(&uri, "uri", "", "Resource or skill URI to read")
	return cmd
}

func mcpShowCommand(get func() *socketClient) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show [SERVER [TOOL]]",
		Short: "Inspect authorized room MCP servers, tools, schemas, resources, and skills (including root-only servers for root)",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var serverName, toolName string
			if len(args) >= 1 {
				serverName = args[0]
			}
			if len(args) == 2 {
				toolName = args[1]
			}
			var out contract.MCPCatalogResponse
			if err := postBoxMCP(cmd.Context(), get(), contract.MCPCatalogPath, contract.MCPCatalogRequest{
				Server: serverName,
			}, &out); err != nil {
				return err
			}
			var servers []mcpfs.Server
			if len(bytes.TrimSpace(out.Servers)) > 0 {
				if err := json.Unmarshal(out.Servers, &servers); err != nil {
					return err
				}
			}
			if toolName != "" {
				for _, s := range servers {
					if s.Name != serverName {
						continue
					}
					for _, t := range s.Tools {
						if t.Name != toolName {
							continue
						}
						if asJSON {
							enc := json.NewEncoder(cmd.OutOrStdout())
							enc.SetIndent("", "  ")
							return enc.Encode(t)
						}
						fmt.Fprintf(cmd.OutOrStdout(), "%s/%s\n", s.Name, t.Name)
						if t.Description != "" {
							fmt.Fprintln(cmd.OutOrStdout(), t.Description)
						}
						if len(t.InputSchema) > 0 {
							var buf bytes.Buffer
							if err := json.Indent(&buf, t.InputSchema, "", "  "); err == nil {
								fmt.Fprintf(cmd.OutOrStdout(), "Schema:\n%s\n", buf.String())
							}
						}
						fmt.Fprintf(cmd.OutOrStdout(), "Invoke: dyna mcp invoke --server %s --tool %s '{}'\n", s.Name, t.Name)
						return nil
					}
				}
				return fmt.Errorf("tool %s not found on MCP server %s", toolName, serverName)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(servers)
			}
			if len(servers) == 0 {
				if serverName != "" {
					return fmt.Errorf("MCP server %s is not available", serverName)
				}
				return nil
			}
			for _, s := range servers {
				nRes, nSkills := 0, 0
				for _, r := range s.Resources {
					if r.Skill {
						nSkills++
					} else {
						nRes++
					}
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%d tools\t%d resources\t%d skills\n", s.Name, len(s.Tools), nRes, nSkills)
				if serverName != "" {
					for _, t := range s.Tools {
						fmt.Fprintf(cmd.OutOrStdout(), "  tool\t%s\t%s\n", t.Name, t.Description)
					}
					for _, r := range s.Resources {
						if r.Skill {
							fmt.Fprintf(cmd.OutOrStdout(), "  skill\t%s\t%s\n", r.URI, r.SkillDescription)
						} else {
							fmt.Fprintf(cmd.OutOrStdout(), "  resource\t%s\t%s\n", r.URI, r.Description)
						}
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print full JSON catalog or tool schema")
	return cmd
}

func mcpSearchCommand(get func() *socketClient) *cobra.Command {
	return &cobra.Command{
		Use:                "search [--index FILE] [--tools] [--resources] [--skills] [--] QUERY",
		Short:              "Search authorized MCP tools, resources, and skills (shared /box/mcp or engine-authorized scope)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Explicit index mode (`--index FILE ...`, emitted by /box/mcp/search) runs locally
			// without an engine roundtrip. Direct queries always query /v1/mcp.catalog.
			if len(args) >= 1 && args[0] == "--index" {
				if err := mcpfs.Search(args, cmd.OutOrStdout()); err != nil {
					cmd.SilenceErrors = true
					fmt.Fprintln(cmd.ErrOrStderr(), err.Error())
					return commandExit(2)
				}
				return nil
			}
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return mcpfs.SearchServers(nil, args, cmd.OutOrStdout())
			}
			var out contract.MCPCatalogResponse
			if err := postBoxMCP(cmd.Context(), get(), contract.MCPCatalogPath, contract.MCPCatalogRequest{}, &out); err != nil {
				return err
			}
			var servers []mcpfs.Server
			if len(bytes.TrimSpace(out.Servers)) > 0 {
				if err := json.Unmarshal(out.Servers, &servers); err != nil {
					return err
				}
			}
			if err := mcpfs.SearchServers(servers, args, cmd.OutOrStdout()); err != nil {
				cmd.SilenceErrors = true
				fmt.Fprintln(cmd.ErrOrStderr(), err.Error())
				return commandExit(2)
			}
			return nil
		},
	}
}
