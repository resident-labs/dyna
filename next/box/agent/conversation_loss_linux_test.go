package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
)

// A broken engine stream and an answered refusal keep the native session.
// Losing ACP during a prompt, on the other hand, must retire the worker.
func TestAgyConversationSurvivesLinkButNotInterruptedProcess(t *testing.T) {
	home := t.TempDir()
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(home, "fake.log")
	t.Setenv("FAKE_AGY_LOG", log)
	t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
	hello := workerHello()
	worker := fakeAgyWorker(t, &hello)
	worker.home = home
	turns := make(chan contract.TurnStart, 1)
	outputs := make(chan contract.TurnOutputRequest, 4)
	reading, replayed := make(chan struct{}), make(chan struct{})
	var connections atomic.Int32
	var mu sync.Mutex
	var tools []string
	var transcript strings.Builder
	var receipts []contract.DeliverySeq
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		reply := json.NewEncoder(w)
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			reply.Encode(hello)
		case "/v1/box/channel":
			first := connections.Add(1) == 1
			for {
				select {
				case <-r.Context().Done():
					return
				case turn := <-turns:
					if reply.Encode(contract.BoxMessage{Body: turn}) != nil || http.NewResponseController(w).Flush() != nil {
						return
					}
					if first {
						// Replay the committed start on a replacement stream while the first prompt is inside a tool.
						select {
						case <-reading:
							turns <- turn
							panic(http.ErrAbortHandler)
						case <-r.Context().Done():
							return
						}
					}
				}
			}
		case "/v1/tool.call":
			var req contract.ToolRequest
			decode(&req)
			if req.Turn != "tools" || r.Header.Get(contract.TurnHeader) != "tools" {
				t.Errorf("wrong tool scope: %s", req.Turn)
			}
			mu.Lock()
			tools = append(tools, req.Tool)
			first := len(tools) == 1
			mu.Unlock()
			if first {
				close(reading)
				select {
				case <-replayed:
				case <-r.Context().Done():
					return
				}
			}
			reply.Encode(contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ok"}}})
		case "/v1/compute.context", "/v1/box.notice", "/v1/turn.activity":
			reply.Encode(struct{}{})
		case "/v1/delivery.done":
			var req contract.DeliveryDoneRequest
			decode(&req)
			mu.Lock()
			receipts = append(receipts, req.Delivery)
			if len(receipts) == 1 {
				close(replayed)
			}
			mu.Unlock()
			reply.Encode(contract.DeliveryDoneResponse{})
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			transcript.Write(req.Bytes)
			mu.Unlock()
			reply.Encode(contract.TranscriptAppendResponse{AckedOffset: req.Offset + int64(len(req.Bytes))})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			reply.Encode(contract.TurnOutputResponse{})
			outputs <- req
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
	done := make(chan error, 1)
	go func() { done <- c.serve(ctx) }()
	for i, tc := range []struct {
		id      contract.TurnID
		text    string
		outcome contract.TurnOutcome
	}{
		{"tools", "role-check", contract.TurnCompleted},
		{"rpc", "rpcerror", contract.TurnFailed},
		{"refusal", "refusal", contract.TurnFailed},
		{"retry", "say intact", contract.TurnCompleted},
		{"lost", "crash", ""},
	} {
		turns <- contract.TurnStart{Turn: tc.id, Model: hello.Model, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Inputs: []contract.TurnInput{{Delivery: contract.DeliverySeq(i + 1), Text: tc.text}}}
		select {
		case result := <-outputs:
			if result.Turn != tc.id || result.Outcome != tc.outcome || tc.id == "retry" && result.Final != "intact" {
				t.Fatalf("unexpected terminal output: %+v", result)
			}
			if tc.id == "tools" && (!strings.Contains(result.Final, `"read":true`) || !strings.Contains(result.Final, `"post":false`)) {
				t.Fatalf("first prompt lacked working MCP: %s", result.Final)
			}
			c.runner.turns.Wait()
		case err := <-done:
			if tc.id != "lost" || err != provider.ErrStateLost {
				t.Fatalf("worker stopped on %s: %v", tc.id, err)
			}
		case <-ctx.Done():
			t.Fatalf("turn %s: %v", tc.id, ctx.Err())
		}
	}
	// No idle checkpoint authorizes a cold process to attach to this session.
	worker.resume = true
	if err := worker.run(ctx, link); err != provider.ErrStateLost {
		t.Fatalf("cold resume: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if connections.Load() != 2 || !slices.Equal(receipts, []contract.DeliverySeq{1, 1, 2, 3, 4, 5}) || !strings.Contains(transcript.String(), `"stopReason":"error"`) || !strings.Contains(transcript.String(), "crash") {
		t.Fatalf("connections %d, receipts %v, transcript %d bytes", connections.Load(), receipts, transcript.Len())
	}
	if !slices.Equal(tools, []string{"read", "write", "bash"}) {
		t.Fatalf("first prompt calls: %v", tools)
	}
	var methods []string
	var session string
	for _, line := range strings.Split(strings.TrimSpace(read(t, log)), "\n") {
		var msg struct {
			Method string
			Params struct{ SessionID string }
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method == "session/prompt" || msg.Method == "session/resume" {
			if session == "" {
				session = msg.Params.SessionID
			}
			if session == "" || msg.Params.SessionID != session {
				t.Fatal("changed native session")
			}
		}
		switch msg.Method {
		case "initialize", "session/new", "session/resume", "session/prompt":
			methods = append(methods, msg.Method)
		}
	}
	// The channel reset and RPC error leave the CLI intact. An answered
	// usage refusal already requests a restart on the *settled* session.
	if !slices.Equal(methods, []string{
		"initialize", "session/new", "session/prompt", "session/prompt", "session/prompt",
		"initialize", "session/resume", "session/prompt", "session/prompt",
	}) {
		t.Fatalf("unexpected ACP calls: %v", methods)
	}
}
