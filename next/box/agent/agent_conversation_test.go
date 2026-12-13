package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestProviderAdvisorOnlyReadsComputeAndResumesItsOwnFile(t *testing.T) {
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
	model := pigtest.NewModel([]pigtest.Block{{Tool: "read", Input: `{"path":"sample.txt"}`}}, []pigtest.Block{{Text: "first answer"}}, []pigtest.Block{{Text: "second answer"}})
	pending := make(chan contract.BoxMessage, 1)
	ended := make(chan contract.AgentEndedRequest, 2)
	var mu sync.Mutex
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
			if req.Final == "" || !strings.Contains(string(transcript), req.Final) {
				t.Errorf("terminal before final transcript: %+v", req)
			}
			ended <- req
		case "/v1/tool.call":
			var req contract.ToolRequest
			decode(&req)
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
		pending <- contract.BoxMessage{Body: contract.AgentTurn{ID: id, Turn: "parent", Delivery: 1, Conversation: &contract.ConversationStart{Generation: hello.Generation}, Persist: true, Tools: contract.AgentReadOnlyTools, Name: "advisor", Profile: contract.WorkflowProfile{Model: hello.Model}, Prompt: "question", TimeoutMS: 10000}}
		select {
		case got := <-ended:
			if got.ID != id || got.Fresh != (i == 0) || got.Outcome != contract.TurnCompleted {
				t.Fatal(got)
			}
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
	body, _ := json.Marshal(model.Requests())
	if !strings.Contains(string(body), "dirty compute only") || strings.Contains(string(body), "wrong provider file") {
		t.Fatal("agent read the wrong workspace")
	}
}
