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

// The scripted CLI attempts every operation, even ones that were not on
// tools/list. No unauthorized request may reach the engine link.
func TestACPAgentGrantsAndNativeSessions(t *testing.T) {
	t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
	sessions := map[string]bool{}
	for _, tc := range []struct {
		name, schemaPrompt string
		writer, post, vibe bool
		exec               bool
	}{
		{name: "vibe-exec", writer: true, post: true, vibe: true, exec: true}, {name: "exec", writer: true, post: true, exec: true},
		{name: "vibe-reader", vibe: true}, {name: "vibe-writer", writer: true, post: true, vibe: true}, {name: "vibe-schema", schemaPrompt: "role-result", vibe: true},
		{name: "reader"}, {name: "writer", writer: true, post: true},
		{name: "schema", schemaPrompt: "role-result"},
		{name: "wait-cancel", schemaPrompt: "role-wait-result", post: true},
		{name: "closing", schemaPrompt: "role-closing"},
		{name: "multiple", schemaPrompt: "role-several"},
		{name: "retry", schemaPrompt: "role-retry"},
		{name: "limit-after", schemaPrompt: "role-limit-after"},
		{name: "limit-only", schemaPrompt: "role-limit-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hello := workerHello()
			hello.Agent, hello.GitHub = true, true
			var worker conversationWorker
			if tc.vibe {
				worker = fakeVibeWorker(t, &hello)
			} else {
				worker = fakeAgyWorker(t, &hello)
			}
			hello.Generation = "gen-" + tc.name
			turn := contract.AgentTurn{
				ID: contract.AgentID("call-" + tc.name), Run: "wf_test", Node: tc.name, Name: tc.name, TimeoutMS: 12000,
				Conversation: &contract.ConversationStart{Generation: hello.Generation}, Profile: contract.WorkflowProfile{Model: hello.Model, Codemode: tc.exec},
				Tools: contract.AgentReadOnlyTools, Prompt: "role-check", Dir: "/box/work/checkout", Post: tc.post,
			}
			if tc.writer {
				turn.Tools, turn.Persist = contract.AgentTools, true
			}
			if tc.schemaPrompt != "" {
				turn.Prompt = tc.schemaPrompt
				turn.Schema = json.RawMessage(`{"type":"object","properties":{"answer":{"const":"ok"}},"required":["answer"]}`)
			}
			var mu sync.Mutex
			var calls []string
			github := fixtureGitHubRead(t, contract.TurnID(turn.ID))
			pending := make(chan contract.AgentTurn, 1)
			if tc.name == "vibe-reader" {
				first := turn
				first.ID = "vibe-setup"
				pending <- first
			} else {
				pending <- turn
			}
			ended := make(chan contract.AgentEndedRequest)
			var transcript string
			var links atomic.Int32
			reset, reconnected := make(chan struct{}), make(chan struct{})
			link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case contract.RuntimeHelloPath:
					json.NewEncoder(w).Encode(hello)
				case contract.GitHubReadPath:
					github.ServeHTTP(w, r)
				case "/v1/box/channel":
					n := links.Add(1)
					if tc.writer && n == 2 {
						close(reconnected)
						<-r.Context().Done()
						return
					}
					select {
					case start := <-pending:
						json.NewEncoder(w).Encode(contract.BoxMessage{Body: start})
					case <-r.Context().Done():
						return
					}
					http.NewResponseController(w).Flush()
					if tc.writer && n == 1 {
						select {
						case <-reset:
							panic(http.ErrAbortHandler)
						case <-r.Context().Done():
						}
					}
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
					if tc.writer && req.Tool == "read" {
						// A channel reset while ACP waits on compute is not native loss.
						close(reset)
						select {
						case <-reconnected:
						case <-r.Context().Done():
							return
						}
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
					select {
					case ended <- req:
						json.NewEncoder(w).Encode(contract.AgentEndedResponse{})
					case <-r.Context().Done():
					}
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					w.WriteHeader(403)
				}
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			home := t.TempDir()
			if tc.name == "vibe-reader" {
				writeSession(t, filepath.Join(home, "fixture"), "setup")
			}
			log := filepath.Join(home, "fake.log")
			t.Setenv("FAKE_AGY_LOG", log)
			cwd := filepath.Join(home, "cwd")
			if err := os.Mkdir(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			worker.home = home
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
			if tc.name == "vibe-reader" {
				if failed := wait(); failed.ID != "vibe-setup" || failed.Outcome != contract.TurnFailed || failed.Abandoned {
					t.Fatalf("setup refusal: %+v", failed)
				}
				writeSession(t, filepath.Join(home, "fixture"), "")
				pending <- turn
			}
			result := wait()
			if tc.writer {
				again := turn
				// A model refusal leaves the native conversation intact.
				again.ID, again.Prompt = "call-refused", "refusal"
				pending <- again
				if refused := wait(); refused.ID != again.ID || refused.Outcome != contract.TurnFailed || refused.Abandoned || refused.Fresh {
					t.Fatalf("refusal: %+v", refused)
				}
				again.ID, again.Prompt, again.Dir = "call-next", "role-tools", "/box/work/next"
				pending <- again
				next := wait()
				if next.Fresh || next.ID != again.ID || next.Outcome != contract.TurnCompleted {
					t.Fatalf("next turn: %+v", next)
				}
				var tools []struct {
					Name        string
					InputSchema struct{ Properties map[string]json.RawMessage }
				}
				if err := json.Unmarshal([]byte(next.Final), &tools); err != nil {
					t.Fatalf("workspace declarations: %v", err)
				}
				var names []string
				for _, tool := range tools {
					names = append(names, tool.Name)
					p := tool.InputSchema.Properties
					if tool.Name == "bash" && (len(p) != 2 || p["command"] == nil || p["timeout"] == nil) {
						t.Errorf("writer did not get synchronous bash: %v", p)
					}
				}
				want := append(slices.Clone(turn.Tools), "post")
				if tc.exec {
					want[slices.Index(want, "bash")] = "exec"
				}
				if !slices.Equal(names, want) {
					t.Errorf("writer saw %v, granted %v", names, want)
				}
				// In contrast, killing the CLI mid-prompt must retire this generation
				// after reporting the interrupted attempt, without replaying it.
				again.ID, again.Prompt = "call-lost", "crash"
				pending <- again
				if lost := wait(); lost.ID != again.ID || lost.Outcome != contract.TurnFailed || !lost.Abandoned || lost.Fresh {
					t.Fatalf("native loss: %+v", lost)
				}
				if err := <-done; err != provider.ErrStateLost {
					t.Fatalf("worker did not retire: %v", err)
				}
				rpc := read(t, log)
				resumeMethod := `"session/resume"`
				if tc.vibe {
					// Only the first CLI warms the private catalog. It must exit
					// before the scoped agent receives tools or a prompt.
					_, afterInit, _ := strings.Cut(rpc, `"method":"initialize"`)
					warm, real, ok := strings.Cut(afterInit, `"method":"initialize"`)
					if !ok || strings.Count(warm, `"method":`) != 1 || !strings.Contains(warm, `"session/new"`) || !strings.Contains(warm, `"mcpServers":[]`) || strings.Contains(warm, "X-Dyna-Conversation") {
						t.Fatal("expected only an unscoped, prompt-free catalog warmup")
					}
					rpc = real
					resumeMethod = `"session/load"`
				}
				if strings.Count(rpc, `"session/new"`) != 1 || strings.Count(rpc, resumeMethod) != 3 || strings.Count(rpc, `"session/prompt"`) != 4 {
					t.Fatal("expected exactly one session and four prompts")
				}
			} else {
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if result.Outcome != contract.TurnCompleted {
				t.Fatalf("agent: %+v", result)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.schemaPrompt != "" {
				// The CLI reports 100 input and 50 cached read tokens per settled
				// prompt. A truncated tail warrants a retry only without an earlier
				// complete result, even if the tail itself parses as valid JSON.
				wantTokens := int64(150)
				if tc.vibe {
					wantTokens = 100
				}
				if tc.name == "retry" || tc.name == "limit-only" {
					wantTokens *= 2
				}
				if string(result.Result) != `{"answer":"ok"}` || len(calls) != 0 || result.Usage.InputTokens != wantTokens {
					t.Fatalf("schema result: %+v, calls: %v", result, calls)
				}
				return
			}
			var report struct {
				Session                                       string
				Read, Write, Bash, Post, Agent, Addon, GitHub bool
			}
			if err := json.Unmarshal([]byte(result.Final), &report); err != nil {
				t.Fatalf("reply: %q: %v", result.Final, err)
			}
			if report.Session == "" || sessions[report.Session] || !report.Read || report.Write != tc.writer || report.Bash != (tc.writer && !tc.exec) || report.Post != tc.post || report.Agent || report.Addon || report.GitHub == tc.writer {
				t.Fatalf("scope: %+v", report)
			}
			sessions[report.Session] = true
			want := []string{"read"}
			counted := 2 // the read and github_read, which goes past compute
			if tc.writer {
				want = append(want, "write", "bash")
				counted = 3
			}
			if tc.exec {
				want = want[:2] // the CLI has no bash to call
				counted--
			}
			if tc.post {
				want = append(want, "post")
				counted++
			}
			if result.ToolCalls != counted {
				t.Errorf("counted %d calls, want %d for %v", result.ToolCalls, counted, want)
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("compute got %v, want %v", calls, want)
			}
		})
	}
}
