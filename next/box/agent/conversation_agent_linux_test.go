package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
)

// The scripted CLI attempts every operation, even ones that were not on
// tools/list. No unauthorized request may reach the engine link.
func TestACPAgentGrantsAndNativeSessions(t *testing.T) {
	t.Setenv(fakeagent.EnvVar, "1")
	t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	account := t.TempDir()
	writeFakeAgyToken(t, account)
	worker := conversationWorker{agyBinary: binary, accountDir: account, agyProxy: "127.0.0.1:1"}
	sessions := map[string]bool{}
	for _, tc := range []struct {
		name                 string
		writer, post, schema bool
	}{
		{name: "reader"}, {name: "writer", writer: true, post: true}, {name: "schema", schema: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hello := workerHello()
			hello.Agent = true
			hello.Harness = contract.HarnessAgy
			hello.Model = contract.ModelChoice{ID: "gemini-3.8-flash", Provider: contract.ModelProviderGoogle, Thinking: contract.ThinkingLow}
			hello.Generation = "gen-" + tc.name
			turn := contract.AgentTurn{
				ID: contract.AgentID("call-" + tc.name), Run: "wf_test", Node: tc.name, Name: tc.name, TimeoutMS: 12000,
				Conversation: &contract.ConversationStart{Generation: hello.Generation}, Profile: contract.WorkflowProfile{Model: hello.Model},
				Tools: contract.AgentReadOnlyTools, Prompt: "role-check", Dir: "/box/work/checkout", Post: tc.post,
			}
			if tc.writer {
				turn.Tools = contract.AgentTools
				hello.MCP = []string{"fixture"}
			}
			if tc.schema {
				turn.Prompt = "role-result"
				turn.Schema = json.RawMessage(`{"type":"object","properties":{"answer":{"const":"ok"}},"required":["answer"]}`)
			}
			var mu sync.Mutex
			var calls []string
			var called bool
			addon := fixtureMCP(t, contract.TurnID(turn.ID), func() { mu.Lock(); called = true; mu.Unlock() })
			pending := make(chan contract.AgentTurn, 1)
			pending <- turn
			ended := make(chan contract.AgentEndedRequest, 1)
			var transcript string
			link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case contract.RuntimeHelloPath:
					json.NewEncoder(w).Encode(hello)
				case "/v1/mcp/fixture/":
					addon.ServeHTTP(w, r)
				case "/v1/box/channel":
					select {
					case start := <-pending:
						json.NewEncoder(w).Encode(contract.BoxMessage{Body: start})
					case <-r.Context().Done():
						return
					}
					http.NewResponseController(w).Flush()
					<-r.Context().Done()
				case "/v1/agent.started":
					var req contract.AgentStartedRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					mu.Lock()
					if req.Transcript == "" || transcript != "" && (req.Transcript != transcript || req.Offset == 0) {
						t.Errorf("agent reopened wrong transcript: %+v after %q", req, transcript)
					}
					transcript = req.Transcript
					mu.Unlock()
					json.NewEncoder(w).Encode(contract.AgentStartedResponse{})
				case "/v1/transcript.append":
					var req contract.TranscriptAppendRequest
					json.NewDecoder(r.Body).Decode(&req)
					json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: req.Offset + int64(len(req.Bytes))})
				case "/v1/tool.call":
					var req contract.ToolRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					if string(req.Turn) != string(turn.ID) || r.Header.Get(contract.TurnHeader) != string(turn.ID) || req.Call == "" {
						t.Errorf("agent call lost pin: %+v", req)
					}
					mu.Lock()
					calls = append(calls, req.Tool)
					mu.Unlock()
					json.NewEncoder(w).Encode(contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "fixture"}}})
				case "/v1/agent.ended":
					var req contract.AgentEndedRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					json.NewEncoder(w).Encode(contract.AgentEndedResponse{})
					ended <- req
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					w.WriteHeader(403)
				}
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			home := t.TempDir()
			t.Setenv("HOME", home)
			cwd := filepath.Join(home, "cwd")
			if err := os.Mkdir(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(cwd)
			done := make(chan error, 1)
			go func() {
				done <- worker.run(ctx, link)
			}()
			wait := func() contract.AgentEndedRequest {
				t.Helper()
				select {
				case result := <-ended:
					return result
				case err := <-done:
					t.Fatalf("agent stopped: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return contract.AgentEndedRequest{}
			}
			result := wait()
			if tc.writer {
				again := turn
				again.ID, again.Prompt, again.Dir = "call-next", "next prompt", "/box/work/next"
				pending <- again
				if next := wait(); next.Fresh || next.ID != again.ID || next.Outcome != contract.TurnCompleted || next.Final != "ok" {
					t.Fatalf("next turn: %+v", next)
				}
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if result.Outcome != contract.TurnCompleted {
				t.Fatalf("agent: %+v", result)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.schema {
				if string(result.Result) != `{"answer":"ok"}` || len(calls) != 0 {
					t.Fatalf("schema result: %+v, calls: %v", result, calls)
				}
				return
			}
			var report struct {
				Session                               string
				Read, Write, Bash, Post, Agent, Addon bool
			}
			if err := json.Unmarshal([]byte(result.Final), &report); err != nil {
				t.Fatalf("reply: %q: %v", result.Final, err)
			}
			if report.Session == "" || sessions[report.Session] || !report.Read || report.Write != tc.writer || report.Bash != tc.writer || report.Post != tc.post || report.Agent || report.Addon != tc.writer || called != tc.writer {
				t.Fatalf("scope: %+v", report)
			}
			sessions[report.Session] = true
			want := []string{"read"}
			if tc.writer {
				want = append(want, "write", "bash")
			}
			if tc.post {
				want = append(want, "post")
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("compute got %v, want %v", calls, want)
			}
		})
	}
}
