package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Exercise both ways into Dyna: PiG's extension replaces post and visual,
// while the rest (and every ACP call) go through the private MCP server.
func TestConversationDynaTools(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy} {
		t.Run(string(adapter), func(t *testing.T) { testConversationDynaTools(t, adapter) })
	}
}

func testConversationDynaTools(t *testing.T, adapter contract.Harness) {
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "tool_search", Input: `{"query":"mcp__dyna__goal"}`}},
		[]pigtest.Block{{Tool: "mcp__dyna__goal", Input: `{"action":"list"}`}},
		[]pigtest.Block{{Tool: "tool_search", Input: `{"query":"mcp__dyna__visual"}`}},
		[]pigtest.Block{{Tool: "mcp__dyna__visual", Input: `{"action":"check","file":"direct.html"}`}},
		[]pigtest.Block{{Tool: "codemode", Input: `{"code":"const post = await tools.mcp__dyna__post({action:'send',text:'progress',endTurn:true}); const visual = await tools.mcp__dyna__visual({action:'check',file:'nested.html'}); return [post.structuredContent,visual.structuredContent];"}`}},
		[]pigtest.Block{{Tool: "mcp__dyna__post", Input: `{"text":"lost reply","endTurn":true}`}},
		[]pigtest.Block{{Tool: "mcp__dyna__post", Input: `{"text":"final reply","endTurn":true}`}},
	)
	var mu sync.Mutex
	var calls []contract.ToolRequest
	got := runConversationTools(t, adapter, model, func(w http.ResponseWriter, r *http.Request) {
		var req contract.ToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		calls = append(calls, req)
		mu.Unlock()
		var args map[string]json.RawMessage
		if json.Unmarshal(req.Args, &args) != nil || args[contract.ToolCallIDArgument] != nil || args[contract.ToolInvocationArgument] != nil ||
			req.Turn != "turn" || r.Header.Get(contract.TurnHeader) != "turn" {
			t.Errorf("bad Dyna call: %+v", req)
		}
		var data string
		switch req.Tool {
		case "mcp__dyna__goal":
			if string(args["action"]) != `"list"` {
				t.Errorf("unexpected goal action: %s", req.Args)
			}
			if adapter == contract.HarnessPig {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrForbidden, Message: "fixture denied"})
				return
			}
			data = `{"listed":true}`
		case "mcp__dyna__visual":
			var path string
			if err := json.Unmarshal(args["file"], &path); err != nil {
				t.Error(err)
			}
			out, _ := json.Marshal(map[string]string{"checked": "checked-" + path})
			data = string(out)
		case "mcp__dyna__post":
			if string(args["text"]) == `"lost reply"` {
				// Compute took the call. A reset must not replay it or end the turn.
				panic(http.ErrAbortHandler)
			}
			data = `{"event":"ev_accepted"}`
		default:
			t.Errorf("unexpected tool: %s", req.Tool)
		}
		json.NewEncoder(w).Encode(contract.ToolResult{Structured: json.RawMessage(data), Content: []contract.ToolContent{{Type: "text", Text: data}}})
	})
	mu.Lock()
	defer mu.Unlock()
	seen := map[string]bool{}
	for _, req := range calls {
		if req.Call == "" || seen[req.Call] {
			t.Fatalf("empty or repeated execution ID: %+v", req)
		}
		if adapter == contract.HarnessAgy && (req.Root != "" || !strings.HasPrefix(req.Call, "mcp_")) {
			t.Errorf("ACP execution had a model call ID: %+v", req)
		}
		seen[req.Call] = true
	}
	if adapter == contract.HarnessAgy {
		if len(calls) != 2 || strings.Count(got.Final, `"listed":true`) != 2 {
			t.Fatalf("compact help should be local, list should run twice: %+v calls=%+v", got, calls)
		}
		return
	}
	if len(calls) != 6 || len(got.EndPosts) != 1 || got.EndPosts[0] != "ev_accepted" {
		t.Fatalf("only the acknowledged direct post may finish: %+v calls=%+v", got, calls)
	}
	for i, root := range []string{"toolu_2_0", "toolu_4_0", "toolu_5_0", "toolu_5_0", "toolu_6_0", "toolu_7_0"} {
		wantNested := i == 2 || i == 3
		if calls[i].Root != root || (calls[i].Call != root) != wantNested {
			t.Errorf("wrong logical ID or root %s: %+v", root, calls[i])
		}
	}
	requests := model.Requests()
	if len(requests) != 7 {
		t.Fatalf("got %d model requests", len(requests))
	}
	for _, want := range []string{"fixture denied", "checked-direct.html", "turnContinues", "checked-nested.html", "outcome is unknown"} {
		if !strings.Contains(requests[6].AllText(), want) {
			t.Errorf("missing Dyna result %q", want)
		}
	}
}

func runConversationTools(t *testing.T, adapter contract.Harness, model *pigtest.Model, tool http.HandlerFunc) contract.TurnEnded {
	t.Helper()
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	t.Chdir(cwd)
	hello := workerHello()
	var worker conversationWorker
	if adapter == contract.HarnessAgy {
		worker = fakeAgyWorker(t, &hello)
	}
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/compute.context", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		case "/v1/tool.call":
			tool(w, r)
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	client := newClient(link)
	go client.Run(ctx)
	c, err := worker.open(ctx, client, hello, home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	defer c.server.Close()
	defer c.native.Close()
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	c.runner.Sink = sink
	turn := contract.TurnStart{Turn: "turn", Model: hello.Model, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Inputs: []contract.TurnInput{{Delivery: 1, Text: "dyna-check"}}}
	if err := c.runner.Handle(ctx, contract.BoxMessage{Body: turn}); err != nil {
		t.Fatal(err)
	}
	var got contract.TurnEnded
	select {
	case got = <-sink.done:
	case err := <-c.runner.Errors():
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return got
}

func TestConversationTaskCompletion(t *testing.T) {
	done := pigtest.Block{Tool: "mcp__dyna__goal", Input: `{"action":"done","summary":"73"}`}
	ack := `{"completedTurn":"turn"}`
	for _, tc := range []struct {
		name     string
		calls    []pigtest.Block
		response string
		failed   bool
		end      bool
	}{
		{"single", []pigtest.Block{done}, ack, false, true},
		{"parallel", []pigtest.Block{done, {Tool: "tool_search", Input: `{"query":"mcp__dyna__post"}`}}, ack, false, true},
		{"nested", []pigtest.Block{{Tool: "codemode", Input: `{"code":"await tools.mcp__dyna__goal({action:'done',summary:'73'}); return 73"}`}}, ack, false, true},
		{"ordinary", []pigtest.Block{done}, `{}`, false, false},
		{"wrong turn", []pigtest.Block{done}, `{"completedTurn":"prior"}`, false, false},
		{"refused", []pigtest.Block{done}, ack, true, false},
		{"other action", []pigtest.Block{{Tool: "mcp__dyna__goal", Input: `{"action":"list"}`}}, ack, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := pigtest.NewModel(
				[]pigtest.Block{{Tool: "tool_search", Input: `{"query":"mcp__dyna__goal"}`}},
				tc.calls,
				[]pigtest.Block{{Text: "continued"}},
			)
			got := runConversationTools(t, contract.HarnessPig, model, func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(contract.ToolResult{IsError: tc.failed, Structured: json.RawMessage(tc.response), Content: []contract.ToolContent{{Type: "text", Text: ack}}})
			})
			requests, final := 3, "continued"
			if tc.end {
				requests, final = 2, ""
			}
			if n := len(model.Requests()); n != requests || got.Outcome != contract.TurnCompleted || got.Final != final {
				t.Fatalf("got %d requests, %+v", n, got)
			}
		})
	}
}
