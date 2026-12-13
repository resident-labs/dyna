package agent

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestWorkflowWorkerOnlyReadsComputeAndResumesItsOwnFile(t *testing.T) {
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
	tools := compute.New(nil).Bind(contract.ToolScope{Dir: checkout, Worker: true, ReadOnly: true})
	model := pigtest.NewModel([]pigtest.Block{{Tool: "read", Input: `{"path":"sample.txt"}`}}, []pigtest.Block{{Text: "first answer"}}, []pigtest.Block{{Tool: "post", Input: `{"text":"reviewed","paths":["sample.txt"]}`}}, []pigtest.Block{{Tool: "StructuredOutput", Input: `{"result":{"count":1}}`}})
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
		turn := contract.AgentTurn{ID: id, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Persist: true, Tools: contract.AgentReadOnlyTools, Run: "run", Node: "test", Name: "reviewer", Post: true, Profile: contract.WorkflowProfile{Model: hello.Model}, Prompt: "question", TimeoutMS: 10000}
		if i == 1 {
			turn.Schema = json.RawMessage(`{"type":"object","required":["count"],"properties":{"count":{"type":"integer"}}}`)
		}
		pending <- contract.BoxMessage{Body: turn}
		select {
		case got := <-ended:
			if got.ID != id || got.Fresh != (i == 0) || got.Outcome != contract.TurnCompleted || got.ToolCalls != i+1 || i == 1 && string(got.Result) != `{"count":1}` {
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
	for i, r := range requests {
		want := []string{"find", "grep", "ls", "post", "read"}
		if i >= 2 && !strings.Contains(r.AllText(), `"name":"StructuredOutput"`) {
			want = append([]string{"StructuredOutput"}, want...)
		}
		if got := slices.DeleteFunc(requestTools(t, r), func(name string) bool { return name == "__pi_deferred_placeholder__" }); !slices.Equal(got, want) {
			t.Fatalf("turn %d: tools %v", i, got)
		}
	}
	body, _ := json.Marshal(requests)
	if !strings.Contains(string(body), "dirty compute only") || strings.Contains(string(body), "wrong provider file") {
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

func TestWorkflowWorkerRefusesAnUnsettledResult(t *testing.T) {
	for _, reason := range []string{"close", "missing file", "unacknowledged tail", "wrong file"} {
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
			resume := ""
			if reason == "wrong file" {
				resume = filepath.Join(dir, "expected.jsonl")
			}
			_, err := run.serveBound(ctx, client, NewTranscript(client, dir), resume, func(context.Context, contract.AgentTurn, string, string, *jsonschema.Schema, func()) (agentSession, error) {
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
