package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

// A room MCP server may even be named github. It only receives bootstrap
// requests, never the query, the local credential, or a tools/call.
func TestDiscoveryRoomListing(t *testing.T) {
	var requests atomic.Int32
	var revoked, looping atomic.Bool
	client := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != contract.RuntimeMCPPath+"github/" || r.Header.Get(conversationHeader) != "" || r.Header.Get(contract.TurnHeader) != "turn" {
			t.Errorf("wrong scope: %s %v", r.URL.Path, r.Header)
		}
		if revoked.Load() {
			http.Error(w, "internal diagnostic", http.StatusForbidden)
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct{ Cursor, ProtocolVersion string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = fmt.Sprintf(`{"protocolVersion":%q,"serverInfo":{"name":"github","version":"1"},"capabilities":{"tools":{}},"instructions":"internal instructions"}`, req.Params.ProtocolVersion)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			if req.Params.Cursor == "" || looping.Load() {
				result = `{"tools":[],"nextCursor":"next-page"}`
			} else if req.Params.Cursor == "next-page" {
				result = `{"tools":[{"name":"lookup","description":"Find documentation.","inputSchema":{"type":"object","properties":{"isbn":{"type":"string"}},"required":["isbn"]}}]}`
			}
		default:
			t.Errorf("unexpected method %q", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	active := contract.TurnID("turn")
	turn := func() contract.TurnID { return active }
	sandbox := sandboxmcp.New(nil, turn, []string{"read"})
	d := newToolDiscovery(client, contract.RuntimeHello{MCP: []string{"github"}}, sandbox, turn, contract.GitHubAgyPath)
	var loaded []string
	d.loaded = func(server, tool string) { loaded = append(loaded, server+"/"+tool) }
	search := func(args string) (string, error) { return d.search(t.Context(), json.RawMessage(args)) }
	for _, input := range []string{`{"server":"hidden","query":"test"}`, `{"server":"../github","tool":"lookup"}`, `{"server":"dyna","tool":"post"}`, `{"server":"sandbox","tool":"write"}`, `{"tool":"lookup"}`, `{"query":""}`, `{"query":"lookup","url":"http://elsewhere"}`} {
		if got, err := search(input); err == nil {
			t.Errorf("%s: %q", input, got)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("ungranted request reached the engine")
	}
	if got, err := search(`{"query":"isbn"}`); err != nil || got != "github / lookup: Find documentation." || len(loaded) != 0 {
		t.Fatalf("ranked result %q, %v, loaded %v", got, err, loaded)
	}
	const exact = `{"server":"github","tool":"lookup"}`
	if got, err := search(exact); err != nil || !strings.Contains(got, `"required":["isbn"]`) || strings.Contains(got, "internal") {
		t.Fatal(got, err)
	}
	if _, err := d.help(t.Context(), "github", "lookup"); err != nil {
		t.Fatal(err)
	}
	looping.Store(true)
	if _, err := search(exact); err == nil || !strings.Contains(err.Error(), "page limit") {
		t.Fatalf("cursor loop: %v", err)
	}
	revoked.Store(true)
	if _, err := search(exact); err == nil || strings.Contains(err.Error(), "internal") {
		t.Fatalf("revoked help: %v", err)
	}
	if got, err := search(`{"query":"read"}`); err != nil || !strings.Contains(got, "sandbox / read") || !strings.Contains(got, "Incomplete search: github") {
		t.Fatal(got, err)
	}
	active = ""
	before := requests.Load()
	if _, err := search(exact); err == nil || requests.Load() != before {
		t.Fatal("search outside turn")
	}
	if !slices.Equal(loaded, []string{"github/lookup"}) {
		t.Fatalf("remembered failed, restored or nonexact help: %v", loaded)
	}
}

func TestDiscoveryBuiltInGitHub(t *testing.T) {
	// The engine uses stateless streamable HTTP with compact declarations
	// and one local help tool. Test both ACP routes with the real SDK.
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "1"}, nil)
	var calls atomic.Int32
	server.AddTool(&mcp.Tool{Name: "pull_request_read", Description: "Read one pull request.", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Error("search invoked a GitHub operation")
		return nil, fmt.Errorf("unexpected call")
	})
	mcp.AddTool(server, &mcp.Tool{Name: "github_help"}, func(_ context.Context, _ *mcp.CallToolRequest, input struct {
		Tool string `json:"tool"`
	}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{IsError: input.Tool != "pull_request_read", Content: []mcp.Content{&mcp.TextContent{Text: `{"required":["pullNumber","method"]}`}}}, nil, nil
	})
	for _, path := range []string{contract.GitHubAgyPath, contract.GitHubReadPath} {
		t.Run(path, func(t *testing.T) {
			client := conversationClient(t, mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
				if r.URL.Path != path || r.Header.Get(contract.TurnHeader) != "live" {
					t.Errorf("wrong route or turn: %s %v", r.URL.Path, r.Header)
				}
				return server
			}, &mcp.StreamableHTTPOptions{Stateless: true}))
			turn := func() contract.TurnID { return "live" }
			d := newToolDiscovery(client, contract.RuntimeHello{GitHub: true}, sandboxmcp.New(nil, turn, nil), turn, path)
			before := calls.Load()
			out, err := d.search(t.Context(), json.RawMessage(`{"query":"read pull requests"}`))
			if err != nil || !strings.HasPrefix(out, "github / pull_request_read:") || calls.Load() != before {
				t.Fatal(out, err)
			}
			out, err = d.search(t.Context(), json.RawMessage(`{"server":"github","tool":"pull_request_read"}`))
			if err != nil || !strings.Contains(out, "pullNumber") || calls.Load() != before+1 {
				t.Fatal(out, err)
			}
			if _, err := d.help(t.Context(), "github", "hidden"); err == nil {
				t.Fatal("hidden tool returned help")
			}
		})
	}
}

func TestDiscoveryLimitsAndScope(t *testing.T) {
	turn := func() contract.TurnID { return "turn" }
	sandbox := sandboxmcp.New(nil, turn, []string{"read"})
	d := newToolDiscovery(nil, contract.RuntimeHello{}, sandbox, turn, contract.GitHubReadPath)
	for i := range 10 {
		d.local["dyna"] = append(d.local["dyna"], sandboxmcp.Tool{Name: fmt.Sprintf("scoped_%d", i), Description: strings.Repeat("Long description. ", 64) + "\nNo second line.", InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	out, err := d.search(t.Context(), json.RawMessage(`{"server":"dyna","query":"scoped"}`))
	if err != nil || strings.Count(out, "dyna / scoped_") != 5 || len(out) > 1024 || strings.Contains(out, "No second line") {
		t.Fatal(out, err)
	}
	if _, err = d.help(t.Context(), "dyna", "question"); err == nil {
		t.Fatal("worker saw the main Dyna registry")
	}
	if _, err = d.help(t.Context(), "sandbox", "bash"); err == nil {
		t.Fatal("reader saw bash")
	}
	d.local["dyna"][0].Description = strings.Repeat("x", 25<<10)
	if _, err = d.help(t.Context(), "dyna", "scoped_0"); err == nil {
		t.Fatal("oversized help returned")
	}
}
