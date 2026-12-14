package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/builtin/toolsearch"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

// toolDiscovery sees the declarations of this one conversation. Only local
// declarations are static. The engine rechecks room and GitHub grants on each
// lookup, including each page of a room server's listing.
type toolDiscovery struct {
	local  map[string][]sandboxmcp.Tool
	paths  map[string]string
	client *http.Client
	turn   func() contract.TurnID
	loaded func(server, tool string)
}

func newToolDiscovery(client *http.Client, hello contract.RuntimeHello, sandbox *sandboxmcp.Server, turn func() contract.TurnID, githubPath string) *toolDiscovery {
	d := &toolDiscovery{client: client, turn: turn, paths: map[string]string{}, local: map[string][]sandboxmcp.Tool{}}
	if hello.GitHub {
		d.paths["github"] = githubPath
	}
	for _, name := range hello.MCP {
		d.paths[name] = contract.RuntimeMCPPath + url.PathEscape(name) + "/"
	}
	sandbox.EnableSearch(d.search)
	d.local["sandbox"] = sandbox.Tools()
	return d
}

func (d *toolDiscovery) note(server, tool string) {
	if d.turn() != "" && d.loaded != nil {
		d.loaded(server, tool)
	}
}

func (d *toolDiscovery) search(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct{ Query, Server, Tool string }
	if d.turn() == "" {
		return "", errors.New("tool search needs an active turn")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > 2048 || dec.Decode(&args) != nil {
		return "", errors.New("pass a short query or an exact server and tool name")
	}
	if args.Tool != "" && args.Server != "" && args.Query == "" {
		text, err := d.help(ctx, args.Server, args.Tool)
		if err == nil {
			d.note(args.Server, args.Tool)
		}
		return text, err
	}
	if strings.TrimSpace(args.Query) == "" || len(args.Query) > 256 || args.Tool != "" {
		return "", errors.New("use {query, server?} with up to 256 bytes of keywords, or {server, tool} for exact help")
	}
	servers := []string{args.Server}
	if args.Server == "" {
		servers = append(slices.Sorted(maps.Keys(d.local)), slices.Sorted(maps.Keys(d.paths))...)
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var docs []toolsearch.Document
	var unavailable []string
	lines := map[string]string{}
	// Keep ranking work bounded even if a server fills every page.
	budget := 1 << 20
	for _, server := range servers {
		err := d.visit(ctx, server, func(tool sandboxmcp.Tool) bool {
			name := server + "__" + tool.Name
			budget -= 128 + len(name) + len(tool.Description) + len(tool.InputSchema)
			if budget < 0 {
				return false
			}
			docs = append(docs, toolsearch.CreateDocument(extension.ToolInfo{Name: name, Description: tool.Description, Parameters: tool.InputSchema}, nil))
			first, _, _ := strings.Cut(tool.Description, "\n")
			if server == "github" {
				first = strings.TrimSuffix(first, " Call github_help for fields.")
			}
			lines[name] = fmt.Sprintf("%s / %.160s: %.160s", server, tool.Name, first)
			return true
		})
		if budget < 0 {
			unavailable = append(unavailable, "search size limit reached, narrow by server")
			break
		}
		if err != nil {
			if args.Server != "" {
				return "", err
			}
			unavailable = append(unavailable, server)
		}
	}
	var out []string
	for _, hit := range toolsearch.NewBm25Ranker().Rank(args.Query, docs, 5) {
		out = append(out, lines[hit.Name])
	}
	if len(out) == 0 {
		out = append(out, "No matching tools.")
	}
	if len(unavailable) != 0 {
		out = append(out, "Incomplete search: "+strings.Join(unavailable, ", "))
	}
	return strings.Join(out, "\n"), nil
}

func (d *toolDiscovery) help(ctx context.Context, server, tool string) (string, error) {
	var text string
	if tool == "" || d.turn() == "" {
		return "", errors.New("tool help needs a tool name and active turn")
	}
	path := d.paths[server]
	if (path == contract.GitHubAgyPath || path == contract.GitHubReadPath) && tool != "github_help" {
		// Only Dyna's own compact GitHub listing omits the full schema.
		// Never invoke any tool on a room MCP server, even one named github.
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		session, err := d.connect(ctx, path)
		if err != nil {
			return "", err
		}
		defer session.Close()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "github_help", Arguments: map[string]string{"tool": tool}})
		if err != nil || result.IsError || len(result.Content) == 0 {
			return "", errors.New("GitHub help unavailable for this tool")
		}
		block, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			return "", errors.New("expected GitHub help text")
		}
		text = block.Text
	} else {
		err := d.visit(ctx, server, func(t sandboxmcp.Tool) bool {
			if t.Name != tool {
				return true
			}
			data, _ := json.Marshal(t)
			text = string(data)
			return false
		})
		if err != nil {
			return "", err
		}
		if text == "" {
			return "", errors.New("no such tool on this server")
		}
	}
	if len(text) > 24<<10 {
		return "", errors.New("the tool declaration exceeds the 24 KiB help limit")
	}
	return text, nil
}

func (d *toolDiscovery) visit(ctx context.Context, server string, yield func(sandboxmcp.Tool) bool) error {
	if tools, ok := d.local[server]; ok {
		for _, tool := range tools {
			if !yield(tool) {
				break
			}
		}
		return nil
	}
	path, ok := d.paths[server]
	if !ok {
		return errors.New("no such server in this conversation")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	session, err := d.connect(ctx, path)
	if err != nil {
		return err
	}
	defer session.Close()
	var params mcp.ListToolsParams
	seen := map[string]bool{}
	for range 16 {
		page, err := session.ListTools(ctx, &params)
		if err != nil {
			return errors.New("tool listing unavailable")
		}
		for _, tool := range page.Tools {
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil {
				return err
			}
			if !yield(sandboxmcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: schema}) {
				return nil
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		if seen[page.NextCursor] {
			break
		}
		seen[page.NextCursor] = true
		params.Cursor = page.NextCursor
	}
	return errors.New("tool listing did not finish within the page limit")
}

// Use the private engine link, not loopback: a loopback request could wait
// behind a pending park while its own caller holds the admission lock.
type discoveryTransport struct {
	http.RoundTripper
	turn contract.TurnID
}

func (t discoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	// Match the Host carried by the loopback MCP proxy.
	r.Host = "127.0.0.1"
	r.Header.Set(contract.TurnHeader, string(t.turn))
	return t.RoundTripper.RoundTrip(r)
}

func (d *toolDiscovery) connect(ctx context.Context, path string) (*mcp.ClientSession, error) {
	transport := &mcp.StreamableClientTransport{Endpoint: "http://dyna" + path, DisableStandaloneSSE: true, MaxRetries: -1,
		HTTPClient: &http.Client{Transport: discoveryTransport{d.client.Transport, d.turn()}}}
	// The gateway supports initialize, not the newer server/discover probe.
	session, err := mcp.NewClient(&mcp.Implementation{Name: "dyna"}, nil).Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		return nil, errors.New("cannot connect to the granted tool server")
	}
	return session, nil
}
