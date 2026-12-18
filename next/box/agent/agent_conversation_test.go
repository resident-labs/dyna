package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestWorkflowWorkerNeverFallsBackToSessionTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	hello := contract.RuntimeHello{Agent: true, Session: "owner", Generation: "bound", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test"}}
	turn := contract.AgentTurn{ID: "attempt", Conversation: &contract.ConversationStart{Generation: hello.Generation}, Profile: contract.WorkflowProfile{Model: hello.Model}, TimeoutMS: 1000}
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/box/channel" {
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(contract.BoxMessage{Body: turn})
	}))
	err := serveAgentTurns(ctx, newClient(link), hello, t.TempDir(), func(context.Context, contract.AgentTurn, string, string, *jsonschema.Schema, func()) (agentSession, error) {
		t.Error("opened a model without workspace grants")
		return nil, errors.New("opened")
	})
	if err == nil || !strings.Contains(err.Error(), "workspace tool grants") {
		t.Fatal(err)
	}
}

func TestWorkflowWorkerOnlyReadsComputeAndResumesItsOwnFile(t *testing.T) {
	testWorkflowWorker(t, true)
}
func TestWorkflowWriterGetsOnlyWorkspaceAndRoleTools(t *testing.T) { testWorkflowWorker(t, false) }

func testWorkflowWorker(t *testing.T, readOnly bool) {
	home, cwd, checkout := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	t.Chdir(cwd)
	for dir, text := range map[string]string{cwd: "wrong provider file", checkout: "dirty compute only"} {
		if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hello := contract.RuntimeHello{Agent: true, Session: "session", Generation: "generation", Harness: contract.HarnessPig, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}, Instructions: "core", Workdir: "/box/work/owner/repo"}
	hello.TextOnlyModels = []contract.TextOnlyModel{{Provider: hello.Model.Provider, Model: hello.Model.ID}}
	granted := contract.AgentReadOnlyTools
	script := [][]pigtest.Block{{{Tool: "read", Input: `{"path":"sample.txt"}`}}}
	hello.GitHub = true
	if readOnly {
		script = append(script, []pigtest.Block{{Tool: "github_read", Input: `{"tool":"list_branches","arguments":{"owner":"o","repo":"r"}}`}})
	} else {
		granted = contract.AgentTools
	}
	tools := compute.New(nil).Bind(contract.ToolScope{Dir: checkout, Worker: true, Tools: granted})
	firstCalls := len(script)
	model := pigtest.NewModel(append(script, []pigtest.Block{{Text: "first answer"}}, []pigtest.Block{{Tool: "post", Input: `{"text":"reviewed","paths":["sample.txt"]}`}}, []pigtest.Block{{Tool: "StructuredOutput", Input: `{"result":{"count":1}}`}})...)
	github := fixtureGitHubRead(t, "one")
	pending := make(chan contract.BoxMessage, 1)
	posted := make(chan struct{}, 1)
	ended := make(chan contract.AgentEndedRequest, 2)
	var mu sync.Mutex
	detached := make(chan struct{}, 2)
	var transcript []byte
	var path string
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case "/v1/box/channel":
			defer func() { detached <- struct{}{} }()
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-pending:
					if json.NewEncoder(w).Encode(msg) != nil || http.NewResponseController(w).Flush() != nil {
						return
					}
				}
			}
		case "/v1/agent.started":
			var req contract.AgentStartedRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if path != "" && path != req.Transcript || req.Offset != int64(len(transcript)) {
				t.Errorf("started %+v after %s, %d bytes", req, path, len(transcript))
			}
			path = req.Transcript
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if path != req.Path || req.Offset != int64(len(transcript)) {
				t.Errorf("append %s from %d after %s, %d bytes", req.Path, req.Offset, path, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
			return
		case "/v1/agent.ended":
			var req contract.AgentEndedRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.ID == "one" && (req.Final == "" || !strings.Contains(string(transcript), req.Final)) || req.ID == "two" && !strings.Contains(string(transcript), "StructuredOutput") {
				t.Errorf("terminal before final transcript: %+v", req)
			}
			ended <- req
		case contract.GitHubReadPath:
			github.ServeHTTP(w, r)
			return
		case "/v1/tool.call":
			var req contract.ToolRequest
			decode(&req)
			if req.Call == "" || r.Header.Get(contract.TurnHeader) != string(req.Turn) {
				t.Errorf("unscoped %+v", req)
			}
			if req.Tool == "post" && req.Turn == "two" {
				if string(req.Args) != `{"text":"reviewed","paths":["sample.txt"]}` || req.Root != req.Call {
					t.Errorf("post %+v", req)
				}
				posted <- struct{}{}
				json.NewEncoder(w).Encode(contract.ToolResult{})
				return
			}
			if req.Tool != "read" || req.Turn != "one" {
				t.Errorf("tool %+v", req)
			}
			json.NewEncoder(w).Encode(tools.Call(r.Context(), req))
			return
		case "/model/v1/messages":
			if pin := r.Header.Get(contract.TurnHeader); pin != "one" && pin != "two" {
				t.Errorf("unscoped model: %q", pin)
			}
			model.ServeHTTP(w, r)
			return
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	client := newClient(link)
	go client.Run(ctx)
	done := make(chan error, 1)
	go func() { done <- runAgentConversation(ctx, client, hello, home, cwd) }()
	for i, id := range []contract.AgentID{"one", "two"} {
		turn := contract.AgentTurn{ID: id, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Persist: true, Tools: granted, Run: "run", Node: "test", Name: "reviewer", Post: true, Profile: contract.WorkflowProfile{Model: hello.Model}, Prompt: "question", TimeoutMS: 10000}
		if i == 1 {
			turn.Schema = json.RawMessage(`{"type":"object","required":["count"],"properties":{"count":{"type":"integer"}}}`)
		}
		pending <- contract.BoxMessage{Body: turn}
		select {
		case got := <-ended:
			if got.ID != id || got.Fresh != (i == 0) || got.Outcome != contract.TurnCompleted || got.ToolCalls != []int{firstCalls, 2}[i] || i == 1 && string(got.Result) != `{"count":1}` {
				t.Fatal(got)
			}
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case <-detached:
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-posted:
	default:
		t.Fatal("missing workflow post")
	}
	requests := model.Requests()
	want := append(slices.Clone(granted), "post")
	if readOnly {
		want = append(want, "github_read")
	}
	slices.Sort(want)
	if got := requestTools(t, requests[0]); !slices.Equal(got, want) {
		t.Fatalf("tools %v, want %v", got, want)
	}
	// A writer can run a command in its own tree, not start a session or host job.
	for _, raw := range requests[0].Tools {
		var tool struct {
			Name, Description string
			Input             struct {
				Properties map[string]json.RawMessage
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatal(err)
		}
		if tool.Name == "bash" {
			fields := tool.Input.Properties
			if len(fields) != 2 || fields["command"] == nil || fields["timeout"] == nil || strings.Contains(tool.Description, "host") || strings.Contains(tool.Description, "job") {
				t.Fatalf("wrong workflow bash declaration: %s", raw)
			}
		}
	}
	body, _ := json.Marshal(requests)
	if strings.Contains(string(body), "fixture-branch") != readOnly || !strings.Contains(string(body), "dirty compute only") || strings.Contains(string(body), "wrong provider file") {
		t.Fatal("agent read the wrong workspace")
	}
}

type unsettledAgent struct {
	agentSession
	file     string
	closeErr error
}

func (s unsettledAgent) Start(context.Context, contract.TurnID, []contract.TurnInput, func()) (contract.TurnEnded, error) {
	return contract.TurnEnded{Outcome: contract.TurnCompleted, Final: "answer"}, nil
}
func (s unsettledAgent) SessionFile() string { return s.file }
func (s unsettledAgent) Close() error        { return s.closeErr }

func TestAgentFinalTranscriptSyncWaitsForRestart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "native.jsonl")
	if err := os.WriteFile(file, []byte("answer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		client := newClient(&http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			body := "{}"
			switch req.URL.Path {
			case "/v1/agent.started":
			case "/v1/transcript.append":
				// The worker has finished, but its final bytes cannot reach
				// the engine until after the five-second native abort window.
				if time.Since(start) < 6*time.Second {
					return nil, io.ErrUnexpectedEOF
				}
				body = `{"ackedOffset":7}`
			default:
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
		go client.Run(ctx)
		transcript := NewTranscript(client, dir)
		run := agentRunning{turn: contract.AgentTurn{ID: "attempt", Conversation: &contract.ConversationStart{Generation: "one"}}}
		_, ended, err := run.serveBound(ctx, client, workerHello(), transcript, "", func(context.Context, contract.AgentTurn, string, string, *jsonschema.Schema, func()) (agentSession, error) {
			return unsettledAgent{file: file}, nil
		})
		if err != nil || !transcript.agentFileSettled(file) || ended.Outcome != contract.TurnCompleted || ended.Final != "answer" {
			t.Fatalf("final sync after %v: result=%+v err=%v", time.Since(start), ended, err)
		}
	})
}

func TestWorkflowWorkerRefusesAnUnsettledResult(t *testing.T) {
	for _, reason := range []string{"close", "missing file", "unacknowledged tail", "missing resume", "wrong file"} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "native.jsonl")
			if reason != "missing file" {
				if err := os.WriteFile(file, []byte("answer\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			client := newClient(conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/agent.started":
				case "/v1/transcript.append":
					if reason != "unacknowledged tail" {
						t.Errorf("unexpected append on %s", reason)
					}
					w.WriteHeader(http.StatusConflict)
					return
				default:
					t.Errorf("worker reported %s despite %s", r.URL.Path, reason)
				}
				w.Write([]byte(`{}`))
			})))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			go client.Run(ctx)
			turn := contract.AgentTurn{ID: "attempt", Run: "wf", Node: "node", Conversation: &contract.ConversationStart{Generation: "one"}}
			run := agentRunning{turn: turn}
			transcript := NewTranscript(client, dir)
			resume := ""
			if reason == "wrong file" || reason == "missing resume" {
				resume = filepath.Join(dir, "expected.jsonl")
				if reason == "wrong file" {
					if err := os.WriteFile(resume, []byte("ack"), 0600); err != nil {
						t.Fatal(err)
					}
					transcript.offsets["expected.jsonl"] = 3
				}
			}
			_, _, err := run.serveBound(ctx, client, workerHello(), transcript, resume, func(context.Context, contract.AgentTurn, string, string, *jsonschema.Schema, func()) (agentSession, error) {
				if reason == "missing resume" {
					t.Fatal("tried to open a missing transcript")
				}
				s := unsettledAgent{file: file}
				if reason == "close" {
					s.closeErr = errors.New("not closed")
				}
				return s, nil
			})
			if err == nil || ctx.Err() != nil {
				t.Fatalf("%s: %v (context %v)", reason, err, ctx.Err())
			}
		})
	}
}

type workflowLinks struct {
	mu       sync.Mutex
	link     http.RoundTripper
	replaced chan struct{}
}

func (l *workflowLinks) CurrentLink() (http.RoundTripper, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.link, l.replaced
}

func (l *workflowLinks) RoundTrip(req *http.Request) (*http.Response, error) {
	link, _ := l.CurrentLink()
	return link.RoundTrip(req)
}

// The channel loses A during the first turn. Its replacement B carries the
// terminal acknowledgement but no new turn. C must get the next reader.
func TestWorkflowWorkerWaitsForTheTerminalLink(t *testing.T) {
	home := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hello := workerHello()
		hello.Agent = true
		var readers, answers []string
		bReady := make(chan struct{})
		links := &workflowLinks{}
		connect := func(name string) {
			links.mu.Lock()
			defer links.mu.Unlock()
			if links.replaced != nil {
				close(links.replaced)
			}
			links.replaced = make(chan struct{})
			links.link = transportFunc(func(req *http.Request) (*http.Response, error) {
				var body any = struct{}{}
				switch req.URL.Path {
				case "/v1/box/channel":
					readers = append(readers, name)
					if name == "B" {
						if len(readers) != 2 {
							return &http.Response{StatusCode: http.StatusConflict, Body: http.NoBody}, nil
						}
						close(bReady)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					body = contract.BoxMessage{Body: contract.AgentTurn{ID: contract.AgentID(name), Persist: true, Tools: contract.AgentReadOnlyTools, Profile: contract.WorkflowProfile{Model: hello.Model}, Conversation: &contract.ConversationStart{Generation: hello.Generation}}}
				case "/v1/agent.started":
				case "/v1/transcript.append":
					body = contract.TranscriptAppendResponse{AckedOffset: 1}
				case "/v1/agent.ended":
					var ended contract.AgentEndedRequest
					if err := json.NewDecoder(req.Body).Decode(&ended); err != nil || ended.Outcome != contract.TurnCompleted {
						t.Errorf("ended %+v (%v)", ended, err)
					}
					answers = append(answers, name+":"+string(ended.ID))
				default:
					t.Errorf("unexpected route %s", req.URL.Path)
				}
				data, _ := json.Marshal(body)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})
		}
		connect("A")
		client := newClient(&http.Client{Transport: links})
		go client.Run(ctx)
		done := make(chan error, 1)
		go func() {
			done <- serveAgentTurns(ctx, client, hello, home, func(ctx context.Context, turn contract.AgentTurn, dir, resume string, _ *jsonschema.Schema, _ func()) (agentSession, error) {
				if _, limited := ctx.Deadline(); limited {
					return nil, errors.New("zero timeout should be unlimited")
				}
				if turn.ID == "A" {
					<-bReady
					resume = filepath.Join(dir, "native.jsonl")
					if err := os.WriteFile(resume, []byte("x"), 0600); err != nil {
						return nil, err
					}
				}
				return unsettledAgent{file: resume}, nil
			})
		}()
		synctest.Wait() // A delivered its prompt, then its reader hit EOF.
		connect("B")
		select {
		case <-bReady:
		case err := <-done:
			t.Fatalf("worker stopped before B: %v", err)
		}
		synctest.Wait()
		if !slices.Equal(readers, []string{"A", "B"}) || !slices.Equal(answers, []string{"B:A"}) {
			t.Fatalf("readers %v, answers %v", readers, answers)
		}
		connect("C")
		synctest.Wait()
		cancel()
		if err := <-done; err != nil || !slices.Equal(readers, []string{"A", "B", "C"}) || !slices.Equal(answers, []string{"B:A", "C:C"}) {
			t.Fatalf("readers %v, answers %v, err %v", readers, answers, err)
		}
	})
}

func TestAgentReportRetriesOnlyTransportFailure(t *testing.T) {
	for _, refused := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			links := &workflowLinks{replaced: make(chan struct{})}
			next := make(chan struct{})
			calls := 0
			links.link = transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if refused {
					return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
				}
				original, _ := io.ReadAll(req.Body)
				close(links.replaced)
				links.replaced = next
				links.link = transportFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					again, _ := io.ReadAll(req.Body)
					if !bytes.Equal(original, again) {
						t.Fatal("changed answer on retry")
					}
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				})
				return nil, io.ErrUnexpectedEOF
			})
			client := newClient(&http.Client{Transport: links})
			replaced, err := client.reportAgent(ctx, contract.AgentEndedRequest{ID: "attempt", Final: "answer", Outcome: contract.TurnCompleted})
			if refused {
				var api apiError
				if calls != 1 || !errors.As(err, &api) || replaced != nil {
					t.Fatalf("refused: calls=%d error=%v", calls, err)
				}
			} else if calls != 2 || err != nil || replaced != next {
				t.Fatalf("calls=%d wrong link=%t error=%v", calls, replaced != next, err)
			}
		})
	}
}

func TestAgentReportWakesOnReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		links := &workflowLinks{replaced: make(chan struct{}), link: transportFunc(func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		})}
		next := make(chan struct{})
		start := time.Now()
		time.AfterFunc(4*time.Second, func() {
			links.mu.Lock()
			defer links.mu.Unlock()
			close(links.replaced)
			links.replaced = next
			links.link = transportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
		})
		client := newClient(&http.Client{Transport: links})
		got, err := client.reportAgent(ctx, contract.AgentEndedRequest{ID: "A", Outcome: contract.TurnCompleted})
		if err != nil || got != next || time.Since(start) != 4*time.Second {
			t.Fatalf("report after %v, replacement=%t: %v", time.Since(start), got == next, err)
		}
	})
}

func TestAgentSuccessorAfterLostTerminalACK(t *testing.T) {
	for _, mode := range []string{"retry in flight", "stale retry first", "late ack"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				hello := workerHello()
				hello.Agent = true
				var opened []contract.AgentID
				committed := make(chan struct{})
				swapped := make(chan struct{})
				settled := make(chan struct{})
				transport := func(id contract.AgentID) transportFunc {
					return func(req *http.Request) (*http.Response, error) {
						var body any = struct{}{}
						switch req.URL.Path {
						case "/v1/box/channel":
							select {
							case <-committed:
								if id == "A" {
									return nil, io.ErrUnexpectedEOF
								}
							default:
							}
							body = contract.BoxMessage{Body: contract.AgentTurn{ID: id, Persist: true, Tools: contract.AgentReadOnlyTools, Profile: contract.WorkflowProfile{Model: hello.Model}, Conversation: &contract.ConversationStart{Generation: hello.Generation}}}
						case "/v1/agent.started":
						case "/v1/transcript.append":
							body = contract.TranscriptAppendResponse{AckedOffset: 1}
						case "/v1/agent.ended":
							var ended contract.AgentEndedRequest
							if err := json.NewDecoder(req.Body).Decode(&ended); err != nil {
								t.Error(err)
							}
							if id == "A" {
								select {
								case <-committed:
								default:
									close(committed)
								}
								if mode == "late ack" {
									<-swapped
									return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
								}
								return nil, io.ErrUnexpectedEOF
							}
							if ended.ID == "A" {
								if mode == "stale retry first" {
									return &http.Response{StatusCode: http.StatusConflict, Body: http.NoBody}, nil
								}
								<-req.Context().Done()
								return nil, req.Context().Err()
							}
							if ended.ID != "B" || ended.Fresh || ended.Outcome != contract.TurnCompleted {
								t.Errorf("wrong successor result: %+v", ended)
							}
							close(settled)
						default:
							t.Errorf("unexpected call %s", req.URL.Path)
						}
						data, _ := json.Marshal(body)
						return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
					}
				}
				links := &workflowLinks{link: transport("A"), replaced: make(chan struct{})}
				client := newClient(&http.Client{Transport: links})
				go client.Run(ctx)
				done := make(chan error, 1)
				go func() {
					done <- serveAgentTurns(ctx, client, hello, home, func(_ context.Context, turn contract.AgentTurn, dir, resume string, _ *jsonschema.Schema, _ func()) (agentSession, error) {
						opened = append(opened, turn.ID)
						file := filepath.Join(dir, "native.jsonl")
						if turn.ID == "A" {
							if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
								return nil, err
							}
						} else if resume != file {
							t.Errorf("lost settled file: %q", resume)
						}
						return unsettledAgent{file: file}, nil
					})
				}()
				select {
				case <-committed:
				case err := <-done:
					t.Fatalf("failed before A settled: %v", err)
				}
				time.Sleep(6 * time.Second) // longer than the abort and sync budget
				links.mu.Lock()
				close(links.replaced)
				links.link, links.replaced = transport("B"), make(chan struct{})
				links.mu.Unlock()
				close(swapped)
				select {
				case <-settled:
				case err := <-done:
					t.Fatalf("worker exited before B settled: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				synctest.Wait()
				cancel()
				if err := <-done; err != nil || !slices.Equal(opened, []contract.AgentID{"A", "B"}) {
					t.Fatalf("opened=%v err=%v", opened, err)
				}
			})
		})
	}
}

func TestAgentRejectsSuccessorDuringExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	hello := workerHello()
	var messages bytes.Buffer
	for _, id := range []contract.AgentID{"A", "B"} {
		turn := contract.AgentTurn{ID: id, Persist: true, Tools: contract.AgentReadOnlyTools, Profile: contract.WorkflowProfile{Model: hello.Model}, Conversation: &contract.ConversationStart{Generation: hello.Generation}}
		if err := json.NewEncoder(&messages).Encode(contract.BoxMessage{Body: turn}); err != nil {
			t.Fatal(err)
		}
	}
	client := newClient(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(&messages)}, nil
	})})
	err := serveAgentTurns(ctx, client, hello, t.TempDir(), func(ctx context.Context, turn contract.AgentTurn, _, _ string, _ *jsonschema.Schema, _ func()) (agentSession, error) {
		if turn.ID != "A" {
			t.Errorf("overlapping turn %s", turn.ID)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err == nil || ctx.Err() != nil {
		t.Fatalf("overlap: %v (ctx %v)", err, ctx.Err())
	}
}
