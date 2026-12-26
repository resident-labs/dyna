package agent

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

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

func TestConversationReadsRetryAfterSiblingCreatesFile(t *testing.T) {
	read := pigtest.Block{Tool: "read", Input: `{"path":"new.txt"}`}
	missing := pigtest.Block{Tool: "read", Input: `{"path":"still-missing"}`}
	model := pigtest.NewModel([]pigtest.Block{
		read, read, missing,
		{Tool: "write", Input: `{"path":"new.txt","content":"now available"}`},
		{Tool: "edit", Input: `{"path":"new.txt"}`}, // refused before reaching compute
	}, []pigtest.Block{missing, missing}, []pigtest.Block{{Text: "done"}})
	workspace := compute.New(nil).Bind(contract.ToolScope{Dir: t.TempDir()})
	misses := make(chan struct{}, 3)
	var mu sync.Mutex
	calls := map[string]int{}
	got := runConversationTools(t, model, func(w http.ResponseWriter, r *http.Request) {
		var req contract.ToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		calls[req.Root]++
		attempt := calls[req.Root]
		mu.Unlock()
		if attempt > 1 && req.Call == req.Root {
			t.Errorf("retry would replay cached miss for %s", req.Call)
		}
		if req.Tool == "write" {
			// Don't let the writer create the file until all three reads missed.
			for range 3 {
				select {
				case <-misses:
				case <-r.Context().Done():
					return
				}
			}
		}
		result := workspace.Call(r.Context(), req)
		if req.Tool == "read" && attempt == 1 && strings.HasPrefix(req.Root, "toolu_1_") && result.IsError {
			misses <- struct{}{}
		}
		json.NewEncoder(w).Encode(result)
	})
	requests := model.Requests()
	if got.Outcome != contract.TurnCompleted || len(requests) != 3 {
		t.Fatalf("got %d requests, %+v", len(requests), got)
	}
	first := requests[1].Messages
	results := string(first[len(first)-1])
	if strings.Count(results, "now available") != 2 || strings.Count(results, "ENOENT") != 1 || strings.Count(results, `"is_error":true`) != 2 {
		t.Fatalf("want two recovered reads, a missing file and a refused edit: %s", results)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]int{"toolu_1_0": 2, "toolu_1_1": 2, "toolu_1_2": 2, "toolu_1_3": 1, "toolu_2_0": 1, "toolu_2_1": 1}
	if !maps.Equal(calls, want) {
		t.Fatalf("only reads with a writer should retry, under their original IDs: %v", calls)
	}
}

func TestConversationTaskCompletion(t *testing.T) {
	done := pigtest.Block{Tool: "bash", Input: `{"command":"dyna task done 73"}`}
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
				var req contract.ToolRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req.Tool == "bash" {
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
