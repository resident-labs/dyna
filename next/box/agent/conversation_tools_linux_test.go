package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// A lost acknowledgment cannot finish the turn. Only the verified CLI receipt can.
func TestConversationEndPost(t *testing.T) {
	cmd := pigtest.Block{Tool: "bash", Input: `{"command":"dyna post --end-turn"}`}
	model := pigtest.NewModel([]pigtest.Block{cmd}, []pigtest.Block{cmd})
	got := runConversationTools(t, model, func(w http.ResponseWriter, r *http.Request) {
		var req contract.ToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Turn != "turn" || req.Call != req.Root || req.Tool != "bash" || r.Header.Get(contract.TurnHeader) != "turn" || r.Header.Get(contract.CanEndTurnHeader) != "1" {
			t.Errorf("incorrect scope: %+v", req)
		}
		if req.Call == "toolu_1_0" {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set(contract.EndPostsHeader, "ev_accepted")
		json.NewEncoder(w).Encode(contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "posted"}}})
	})
	if len(model.Requests()) != 2 || got.Outcome != contract.TurnCompleted || !slices.Equal(got.EndPosts, []contract.EventID{"ev_accepted"}) || got.Final != "" {
		t.Fatal(got)
	}
}

func runConversationTools(t *testing.T, model *pigtest.Model, tool http.HandlerFunc) contract.TurnEnded {
	t.Helper()
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	t.Chdir(cwd)
	hello := workerHello()
	var worker conversationWorker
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
	turn := contract.TurnStart{Turn: "turn", Model: hello.Model, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Inputs: []contract.TurnInput{{Delivery: 1, Text: "run"}}}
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
	done := pigtest.Block{Tool: "bash", Input: `{"command":"dyna goal done --summary 73"}`}
	for _, tc := range []struct {
		name    string
		calls   []pigtest.Block
		receipt string
		end     bool
	}{
		{"single", []pigtest.Block{done}, "turn", true},
		{"parallel", []pigtest.Block{done, {Tool: "read", Input: `{"path":"notes"}`}}, "turn", true},
		{"ordinary", []pigtest.Block{done}, "", false},
		{"another turn", []pigtest.Block{done}, "prior", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := pigtest.NewModel(tc.calls, []pigtest.Block{{Text: "continued"}})
			got := runConversationTools(t, model, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(contract.CanEndTurnHeader) == "1" {
					w.Header().Set(contract.TaskCompletedHeader, tc.receipt)
				}
				json.NewEncoder(w).Encode(contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: `{"completedTurn":"turn"}`}}})
			})
			requests, final := 2, "continued"
			if tc.end {
				requests, final = 1, ""
			}
			if n := len(model.Requests()); n != requests || got.Outcome != contract.TurnCompleted || got.Final != final {
				t.Fatalf("got %d requests, %+v", n, got)
			}
		})
	}
}
