package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/contract"
)

// roomServer is a room MCP server over streamable HTTP that wants its header: echo answers, wait runs until its call is
// stopped, and a resource stands for everything a runtime is not served.
func roomServer(t *testing.T, instructions string) (string, *atomic.Int32) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "room", Version: "1"}, &mcp.ServerOptions{Instructions: instructions})
	var calls atomic.Int32
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Text string `json:"text"`
	}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo " + in.Text}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "big"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", mcpAnswerBytes)}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "bigerror"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		// Half the bound as the server writes it, three times the bound as compute.answer carries it.
		return nil, nil, &jsonrpc.Error{Code: -32000, Message: strings.Repeat("<", mcpAnswerBytes/2)}
	})
	mcp.AddTool(server, &mcp.Tool{Name: "wait"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	server.AddResource(&mcp.Resource{URI: "file:///secret", Name: "secret"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "file:///secret", Text: "secret"}}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer room" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(web.Close)
	return web.URL, &calls
}

func mcpServer(t *testing.T) (*Server, *answers, *atomic.Int32) {
	t.Helper()
	s, a, _ := newServer(t)
	url, calls := roomServer(t, "")
	s.MCP = map[string]MCPServer{"room": {URL: url, Headers: map[string]string{"Authorization": "Bearer room"}}}
	return s, a, calls
}

func mcpCallOf(id, turn, server, body string) contract.ComputeCall {
	return contract.ComputeCall{ID: id, Workspace: "w1", Turn: contract.TurnID(turn), MCP: &contract.ComputeMCP{Server: server, Body: json.RawMessage(body)}}
}

// mcpAnswer decodes an answer's one JSON-RPC response.
func mcpAnswer(t *testing.T, answer contract.ComputeAnswerRequest) (result map[string]any, code float64) {
	t.Helper()
	if answer.Error != nil {
		t.Fatalf("refused: %+v", answer.Error)
	}
	var response struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Code float64 `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(answer.MCP, &response); err != nil {
		t.Fatalf("%s: %v", answer.MCP, err)
	}
	if response.Error != nil {
		return nil, response.Error.Code
	}
	return response.Result, 0
}

// Starting a session and listing the tools come outside a turn: the box answers from its own session with the server, keeps
// no record, and answers a delivery again again. The runtime is offered the tools alone.
func TestMCPBootstrapKeepsNoRecord(t *testing.T) {
	s, a, _ := mcpServer(t)
	ctx := context.Background()
	s.Handle(ctx, mcpCallOf("m1", "", "room", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"runtime","version":"1"}}}`))
	result, _ := mcpAnswer(t, a.wait(t, "m1"))
	capabilities, _ := json.Marshal(result["capabilities"])
	if result["protocolVersion"] != "2025-06-18" || string(capabilities) != `{"tools":{}}` {
		t.Fatalf("initialize %v", result)
	}
	s.Handle(ctx, mcpCallOf("m2", "", "room", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if answer := a.wait(t, "m2"); !strings.Contains(string(answer.MCP), `"name":"echo"`) {
		t.Fatalf("tools/list %s", answer.MCP)
	}
	s.Handle(ctx, mcpCallOf("m3", "", "room", `{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if answer := a.wait(t, "m3"); answer.Error != nil || len(answer.MCP) != 0 {
		t.Fatalf("a notification answered %+v", answer)
	}
	s.Handle(ctx, mcpCallOf("m2", "", "room", `{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	waitUntil(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return strings.Contains(string(a.got["m2"].MCP), `"id":3`)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.turns) != 0 {
		t.Fatalf("kept %v", s.turns)
	}
}

// A tool call is its turn's: it runs once for each request, gets the server's answer, and the server's resources and anything
// else are not served.
func TestMCPToolCallsAreTheTurns(t *testing.T) {
	s, a, calls := mcpServer(t)
	ctx := context.Background()
	s.Handle(ctx, mcpCallOf("m1", "turn_a", "room", `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`))
	s.Handle(ctx, mcpCallOf("m1", "turn_a", "room", `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`))
	result, _ := mcpAnswer(t, a.wait(t, "m1"))
	if content, _ := json.Marshal(result["content"]); !strings.Contains(string(content), "echo hi") {
		t.Fatalf("tools/call %v", result)
	}
	// Another request is another call, though a runtime may use its JSON-RPC ID again.
	s.Handle(ctx, mcpCallOf("m1b", "turn_a", "room", `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"echo","arguments":{"text":"again"}}}`))
	if result, _ := mcpAnswer(t, a.wait(t, "m1b")); !strings.Contains(fmt.Sprint(result["content"]), "echo again") {
		t.Fatalf("the same JSON-RPC ID again: %v", result)
	}
	for id, body := range map[string]string{
		"m2": `{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
		"m3": `{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"file:///secret"}}`,
		"m4": `{"jsonrpc":"2.0","id":6,"method":"prompts/list"}`,
	} {
		s.Handle(ctx, mcpCallOf(id, "turn_a", "room", body))
		if _, code := mcpAnswer(t, a.wait(t, id)); code != -32601 {
			t.Fatalf("%s answered %v", body, code)
		}
	}
	// A batch's answers would add up past any bound, so none of its calls runs.
	s.Handle(ctx, mcpCallOf("m4b", "turn_a", "room", `[{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"echo","arguments":{"text":"batch"}}}]`))
	if answer := a.wait(t, "m4b"); answer.Error == nil || answer.Error.Code != contract.ErrInvalid || len(answer.MCP) != 0 {
		t.Fatalf("a batch: %+v", answer)
	}
	s.Handle(ctx, mcpCallOf("m5", "turn_a", "elsewhere", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`))
	if answer := a.wait(t, "m5"); answer.Error == nil || answer.Error.Code != contract.ErrUnavailable {
		t.Fatalf("a server the box has not: %+v", answer)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "j1", Workspace: "w1", Turn: "turn_a", Jobs: true})
	a.wait(t, "j1")
	s.Handle(ctx, mcpCallOf("m6", "turn_a", "room", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"echo","arguments":{"text":"late"}}}`))
	if answer := a.wait(t, "m6"); answer.Error == nil || answer.Error.Message != Sealed {
		t.Fatalf("after the turn's end: %+v", answer)
	}
	if calls.Load() != 2 {
		t.Fatalf("the tool ran %d times", calls.Load())
	}
}

// A server's answer larger than a runtime takes is not passed on: the runtime is told the call ran and its result is unknown,
// in an answer well within what compute.answer carries.
func TestMCPAnswersAreBounded(t *testing.T) {
	s, a, calls := mcpServer(t)
	ctx := context.Background()
	// A large result and a large error alike.
	for id, tool := range map[string]string{"m1": "big", "m2": "bigerror"} {
		s.Handle(ctx, mcpCallOf(id, "turn_a", "room", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+tool+`"}}`))
		answer := a.wait(t, id)
		if _, code := mcpAnswer(t, answer); code != -32603 || len(answer.MCP) > 1024 || !strings.Contains(string(answer.MCP), `"id":7`) || !strings.Contains(string(answer.MCP), "unknown") {
			t.Fatalf("%s: %d bytes, %.300s", tool, len(answer.MCP), answer.MCP)
		}
	}
	// An ID that leaves no room for an answer naming it: the call ran, and only compute's own refusal says so.
	s.Handle(ctx, mcpCallOf("m3", "turn_a", "room", `{"jsonrpc":"2.0","id":"`+strings.Repeat("i", mcpAnswerBytes)+`","method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`))
	if answer := a.wait(t, "m3"); answer.Error == nil || answer.Error.Code != contract.ErrUnavailable || len(answer.MCP) != 0 || !strings.Contains(answer.Error.Message, "unknown") {
		t.Fatalf("a large ID: %d bytes, %+v", len(answer.MCP), answer.Error)
	}
	if calls.Load() != 3 {
		t.Fatalf("the tools ran %d times", calls.Load())
	}
	// An initialize's instructions are the server's too.
	escaped, _ := roomServer(t, strings.Repeat("<", mcpAnswerBytes/2))
	// A server that cannot start says why, though not with a diagnostic of any size.
	s.MCP = map[string]MCPServer{"escaped": {URL: escaped, Headers: map[string]string{"Authorization": "Bearer room"}}, "huge": {Command: strings.Repeat("x", 2*mcpProblemBytes)}}
	s.Handle(ctx, mcpCallOf("m4", "", "escaped", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	if answer := a.wait(t, "m4"); !strings.Contains(string(answer.MCP), "outcome is unknown") || len(answer.MCP) > 1024 {
		t.Fatalf("escaped initialize: %d bytes, %.300s", len(answer.MCP), answer.MCP)
	}
	s.Handle(ctx, mcpCallOf("m5", "", "huge", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if answer := a.wait(t, "m5"); answer.Error == nil || len(answer.Error.Message) > mcpProblemBytes || !strings.Contains(answer.Error.Message, "unknown") {
		t.Fatalf("a large diagnostic: %+v", answer.Error)
	}
}

// A turn's end stops its MCP calls from waiting, and answers only after theirs.
func TestJobsStopTheTurnsMCPCalls(t *testing.T) {
	s, a, calls := mcpServer(t)
	ctx := context.Background()
	s.Handle(ctx, mcpCallOf("m1", "turn_a", "room", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}`))
	waitUntil(t, func() bool { return calls.Load() == 1 })
	s.Handle(ctx, contract.ComputeCall{ID: "j1", Workspace: "w1", Turn: "turn_a", Jobs: true})
	a.wait(t, "j1")
	a.mu.Lock()
	answer, ok := a.got["m1"]
	a.mu.Unlock()
	if !ok {
		t.Fatal("the turn ended before its MCP call was answered")
	}
	if _, code := mcpAnswer(t, answer); code == 0 {
		t.Fatalf("a stopped call answered %s", answer.MCP)
	}
}
