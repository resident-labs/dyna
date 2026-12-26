package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
)

// A replacement engine assigns a fresh compute ID. The box joins by turn and
// tool call instead, whether the first answer was delivered or not.
func TestWorkerRecoversBoxCall(t *testing.T) {
	for _, mode := range []string{"before headers", "partial body", "before send", "recovery refused"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr transport
				var effects atomic.Int32
				answers := make(chan contract.ComputeAnswerRequest, 2)
				box := compute.Server{Workspace: "ws", Executor: &compute.Executor{Script: func(ctx context.Context, scope contract.ToolScope, req contract.ToolRequest) contract.ToolResult {
					effects.Add(1)
					return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "done"}}}
				}}, Answer: func(_ context.Context, answer contract.ComputeAnswerRequest) error { answers <- answer; return nil }}
				request := contract.ToolRequest{Turn: "turn", Call: "one", Root: "root", Tool: contract.ExecTool, Args: json.RawMessage(`{"code":"test"}`)}
				handle := func(id string) http.HandlerFunc {
					return func(w http.ResponseWriter, r *http.Request) {
						var req contract.ToolRequest
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Call != request.Call || req.Turn != request.Turn || req.Root != request.Root || string(req.Args) != string(request.Args) || r.Header.Get(contract.TurnHeader) != string(request.Turn) {
							t.Errorf("changed request: %+v %v", req, err)
							return
						}
						if id == "new" && mode == "recovery refused" {
							w.WriteHeader(http.StatusServiceUnavailable)
							io.WriteString(w, `{"code":"unavailable","message":"engine shutting down, this call did not run"}`)
							return
						}
						box.Handle(t.Context(), contract.ComputeCall{ID: id, Turn: req.Turn, Tool: &req, Workspace: "ws"})
						answer := <-answers
						if id == "old" {
							if mode == "partial body" {
								io.WriteString(w, `{"content":[`)
								http.NewResponseController(w).Flush()
							}
							<-r.Context().Done()
							return
						}
						w.Header().Set(contract.TaskCompletedHeader, "turn")
						json.NewEncoder(w).Encode(answer.Tool)
					}
				}
				old := attachModelLink(t, &tr, handle("old"))
				if mode == "before send" {
					old.Close()
				}
				remote := compute.NewRemote(&http.Client{Transport: &tr})
				done := make(chan contract.ToolResult, 1)
				go func() { done <- remote.Call(t.Context(), request) }()
				synctest.Wait()
				old.Close()
				synctest.Wait()
				select {
				case got := <-done:
					t.Fatalf("did not wait for a new engine: %+v", got)
				default:
				}
				attachModelLink(t, &tr, handle("new"))
				got := <-done
				if effects.Load() != 1 {
					t.Fatalf("ran %d times", effects.Load())
				}
				if mode == "recovery refused" {
					if !strings.Contains(got.Error, "outcome is unknown") || !strings.Contains(got.Error, "recovery failed: engine shutting down") {
						t.Fatalf("original ran, but worker reported %q", got.Error)
					}
					return
				}
				if got.Error != "" || got.TaskCompleted != "turn" || len(got.Content) != 1 || got.Content[0].Text != "done" {
					t.Fatalf("result %+v, effects %d", got, effects.Load())
				}
			})
		})
	}
}

func TestWorkerBoxCallStopsWaiting(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "refused", "malformed", "post", "second drop"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr transport
				var attempts atomic.Int32
				handler := func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					switch mode {
					case "malformed":
						io.WriteString(w, `{"content":true}`)
						return
					case "refused":
						w.WriteHeader(http.StatusServiceUnavailable)
						io.WriteString(w, `{"code":"unavailable","message":"did not run"}`)
						return
					}
					panic(http.ErrAbortHandler)
				}
				attachModelLink(t, &tr, handler)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := contract.ToolRequest{Turn: "turn", Call: "one", Tool: "edit"}
				if mode == "post" {
					request.Tool = "post"
				}
				done := make(chan contract.ToolResult, 1)
				start := time.Now()
				go func() { done <- compute.NewRemote(&http.Client{Transport: &tr}).Call(ctx, request) }()
				synctest.Wait()
				want := int32(1)
				var wait time.Duration
				switch mode {
				case "cancel":
					cancel()
				case "timeout":
					wait = 2 * time.Minute
				case "second drop":
					want = 2
					attachModelLink(t, &tr, handler)
				}
				got := <-done
				if got.Error == "" || attempts.Load() != want || time.Since(start) != wait {
					t.Fatalf("%+v, attempts %d, waited %v", got, attempts.Load(), time.Since(start))
				}
				if mode != "refused" && !strings.Contains(got.Error, "outcome is unknown") {
					t.Error(got.Error)
				}
				if mode == "cancel" && !strings.Contains(got.Error, "canceled") {
					t.Error(got.Error)
				}
			})
		})
	}
}
