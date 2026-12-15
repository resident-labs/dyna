package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/resident-labs/dyna/box/mcpfs"
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

// mcpfsCommand manages the host-side dyna-mcpfs.service mount and per-box scope registrations.
func mcpfsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "mcpfs", Hidden: true}
	var dir, control, sockets string
	var allowOther bool
	mount := &cobra.Command{Use: "mount", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		d := mcpfs.NewDaemon(mcpfs.DaemonConfig{
			MountDir:      dir,
			ControlSocket: control,
			SocketsDir:    sockets,
			AllowOther:    allowOther,
		})
		return d.Serve(ctx)
	}}
	mount.Flags().StringVar(&dir, "dir", "", "Host folder to mount the read-only mcpfs root")
	mount.Flags().StringVar(&control, "control", "", "Host-only control Unix socket path")
	mount.Flags().StringVar(&sockets, "sockets", "", "Host directory for per-box isolated Unix sockets")
	mount.Flags().BoolVar(&allowOther, "allow-other", false, "Allow rootless containers to traverse the FUSE mount")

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

	cmd.AddCommand(mount, register, unregister)
	return cmd
}

const defaultMCPSearchScript = "/box/mcp/search"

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
			payload, err := json.Marshal(contract.MCPInvokeRequest{
				Server:    inv.Server,
				Tool:      inv.Tool,
				Arguments: inv.Arguments,
			})
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, "http://dyna"+contract.MCPInvokePath, bytes.NewReader(payload))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := get().http.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				problem := contract.ReadError(resp.Body)
				if problem.Message != "" {
					return fmt.Errorf("%s", problem.Message)
				}
				return fmt.Errorf("mcp invoke failed: %s", resp.Status)
			}
			var out contract.MCPInvokeResponse
			data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			if err != nil {
				return err
			}
			if err := json.Unmarshal(data, &out); err != nil {
				return err
			}
			var buf bytes.Buffer
			raw := bytes.TrimSpace(out.Result)
			if len(raw) == 0 {
				raw = []byte("{}")
			}
			if inv.Pretty {
				if err := json.Indent(&buf, raw, "", "  "); err != nil {
					buf.Write(raw)
				}
			} else {
				if err := json.Compact(&buf, raw); err != nil {
					buf.Write(raw)
				}
			}
			buf.WriteByte('\n')
			if _, err := cmd.OutOrStdout().Write(buf.Bytes()); err != nil {
				return err
			}
			if out.IsError {
				cmd.SilenceErrors = true
				return commandExit(1)
			}
			return nil
		},
	}
}

func mcpSearchCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "search [--tools] [--resources] [--skills] [--] QUERY",
		Short:              "Search /box/mcp tools, resources, and skills locally",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && needsDefaultSearchScript(args[0]) {
				if _, err := os.Stat(defaultMCPSearchScript); err == nil {
					args = append([]string{defaultMCPSearchScript}, args...)
				}
			}
			err := mcpfs.Search(args, cmd.OutOrStdout())
			if err != nil {
				cmd.SilenceErrors = true
				fmt.Fprintln(cmd.ErrOrStderr(), err.Error())
				return commandExit(2)
			}
			return nil
		},
	}
}

func needsDefaultSearchScript(first string) bool {
	if strings.HasPrefix(first, "-") {
		return true
	}
	info, err := os.Stat(first)
	return err != nil || info.IsDir()
}
