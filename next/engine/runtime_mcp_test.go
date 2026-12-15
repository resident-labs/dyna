package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// A runtime reaches the room's MCP servers its RuntimeHello names, and no other, over its own stream: the engine checks the
// call's pin and the grant in one read of the binding, and only a granted server's call reaches the box. A room server named
// github takes the place of the engine's GitHub tools, as it does in a box.
func TestRoomMCPCallsAreTheConversationsGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	s.SetLayout(box.Layout{Data: t.TempDir(), HostData: t.TempDir()})
	s.SetGitHubTools(http.NotFoundHandler())
	sid := startOn(t, s, room, "mcp", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	host := &switchHost{fakeRuntimes: fakeRuntimes{names: map[contract.AccountProvider]private.Activation{}}, links: make(chan switchLink)}
	actions := s.providerGate
	actions.SetProviderRuntimes(host, contract.HarnessPig)
	if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: "a", Provider: "codex", Record: []byte("{}")}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.store.BindAccount(ctx, "a", "a", contract.ProviderOpenAI, "a"); err != nil {
		t.Fatal(err)
	}
	actions.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "a", State: model.CredentialConnected, Models: []string{"m", "next"}}}, nil
	}
	if _, p := actions.AccountsActivate(ctx, owner, contract.AccountsActivateRequest{Account: "a", Confirm: true}); p != nil {
		t.Fatal(p)
	}
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
		t.Fatal(p)
	}

	upstream := mcp.NewServer(&mcp.Implementation{Name: "room", Version: "1"}, nil)
	mcp.AddTool(upstream, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Text string `json:"text"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo " + in.Text}}}, nil, nil
	})
	web := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	t.Cleanup(web.Close)
	mcpServers := map[string]compute.MCPServer{}
	for _, req := range []contract.MCPAddRequest{
		{Name: "global", URL: web.URL, Global: true},
		{Name: "tools", URL: web.URL, Room: room},
		{Name: "private", URL: web.URL, Room: room, RootOnly: true},
		{Name: "off", URL: web.URL, Room: room},
	} {
		resp, p := s.MCPAdd(ctx, owner, req)
		if p != nil {
			t.Fatal(req.Name, p)
		}
		mcpServers[req.Name] = compute.MCPServer{URL: web.URL, Binding: resp.Item.Binding}
	}
	if _, p := s.AddonSetEnabled(ctx, owner, contract.AddonSetEnabledRequest{Kind: contract.AddonMCP, Name: "off", Room: room, Enabled: false}); p != nil {
		t.Fatal(p)
	}

	server := api.New(newBoxService(s), nil)
	server.SetConversations(s)
	s.SetRuntime(ctx, ctx, host, server.Conversation)
	b := newComputeBox(t, s, sid, "compute")
	// The box installed every server, so only the engine's grant keeps a runtime from the ones it was not given.
	b.server.SetMCP(mcpServers)
	messages, p := testChannel(t, s, ctx, caller)
	if p != nil {
		t.Fatal(p)
	}
	b.serve(ctx, messages)
	wakeSession(t, s, ctx, room, sid)
	var link switchLink
	select {
	case link = <-host.links:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel", nil)
	resp, err := link.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m contract.BoxMessage
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	start, ok := m.Body.(contract.TurnStart)
	if !ok {
		t.Fatalf("dispatch %+v", m.Body)
	}

	hello := func() contract.RuntimeHello {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna"+contract.RuntimeHelloPath, nil)
		resp, err := link.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var hello contract.RuntimeHello
		if err := json.NewDecoder(resp.Body).Decode(&hello); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("hello %s: %v", resp.Status, err)
		}
		return hello
	}
	if got := hello(); !slices.Equal(got.MCP, []string{"global", "tools"}) || !got.GitHub {
		t.Fatalf("hello MCP %v github %v", got.MCP, got.GitHub)
	}
	call := func(server string, turn contract.TurnID, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna"+contract.RuntimeMCPPath+server+"/", strings.NewReader(body))
		if turn != "" {
			req.Header.Set(contract.TurnHeader, string(turn))
		}
		resp, err := link.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	if code, body := call("tools", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`); code != http.StatusOK || !strings.Contains(body, `"tools":{}`) {
		t.Fatalf("initialize: %d %s", code, body)
	}
	if code, body := call("tools", "", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != http.StatusAccepted {
		t.Fatalf("initialized: %d %s", code, body)
	}
	toolCall := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`
	if code, body := call("global", start.Turn, toolCall); code != http.StatusOK || !strings.Contains(body, "echo hi") {
		t.Fatalf("tools/call: %d %s", code, body)
	}
	sent := len(b.calls)
	for _, tc := range []struct {
		server string
		turn   contract.TurnID
		code   int
	}{{"private", start.Turn, http.StatusForbidden}, {"off", start.Turn, http.StatusForbidden}, {"github", start.Turn, http.StatusForbidden}, {"tools", "turn_other", http.StatusConflict}, {"tools", "", http.StatusBadRequest}} {
		if code, body := call(tc.server, tc.turn, toolCall); code != tc.code {
			t.Fatalf("%s in %q: %d %s", tc.server, tc.turn, code, body)
		}
	}
	// Starting a session with a server not granted is refused as well.
	if code, body := call("private", "", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`); code != http.StatusForbidden {
		t.Fatalf("private tools/list: %d %s", code, body)
	}
	if len(b.calls) != sent {
		t.Fatal("a refused call reached the box")
	}

	// The room's own github comes first, as in a box.
	ghAdded, p := s.MCPAdd(ctx, owner, contract.MCPAddRequest{Name: "github", URL: web.URL, Room: room})
	if p != nil {
		t.Fatal(p)
	}
	mcpServers["github"] = compute.MCPServer{URL: web.URL, Binding: ghAdded.Item.Binding}
	b.server.SetMCP(mcpServers)
	if got := hello(); !slices.Contains(got.MCP, "github") || got.GitHub {
		t.Fatalf("hello MCP %v github %v", got.MCP, got.GitHub)
	}
	if code, body := call("github", start.Turn, toolCall); code != http.StatusOK || !strings.Contains(body, "echo hi") {
		t.Fatalf("room github: %d %s", code, body)
	}
}
