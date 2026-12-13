package agent

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func workerHello() contract.RuntimeHello {
	return contract.RuntimeHello{
		Session: "ses_one", Generation: "generation-one", Harness: contract.HarnessPig,
		Model:          contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		TextOnlyModels: []contract.TextOnlyModel{{Provider: contract.ModelProviderAnthropic, Model: "test-model"}},
		Instructions:   "You are a test worker.", Workdir: "/box/work/repo",
	}
}

func TestConversationRejectsAnotherGenerationOrModel(t *testing.T) {
	hello := workerHello()
	for _, msg := range []contract.BoxMessage{
		{Body: contract.TurnStart{Turn: "turn", Model: hello.Model}},
		{Body: contract.TurnStart{Turn: "turn", Model: hello.Model, Conversation: &contract.ConversationStart{Generation: "older"}}},
		{Body: contract.TurnStart{Turn: "turn", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "another"}, Conversation: &contract.ConversationStart{Generation: hello.Generation}}},
		{Body: contract.HandoffAsk{Generation: "older", Request: "req"}},
		{Body: contract.Compact{}},
		{Body: contract.SaveDiff{}},
	} {
		if checkConversationMessage(hello, msg) == nil {
			t.Errorf("accepted wrong message %+v", msg.Body)
		}
	}
}

func TestIdleConversationResumesOnlyTheAcknowledgedFile(t *testing.T) {
	hello := workerHello()
	dir := filepath.Join(t.TempDir(), "sessions")
	transcript := NewTranscript(&transcriptEngine{}, dir)
	if resume, err := transcript.openConversation(hello, false); err != nil || resume != "" {
		t.Fatalf("first open: %q %v", resume, err)
	}
	file := filepath.Join(dir, "current.jsonl")
	writeSession(t, file, "acknowledged")
	if transcript.checkpoint(hello, file) {
		t.Fatal("evicted with an unsent transcript")
	}
	if err := transcript.Sync(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	if !transcript.checkpoint(hello, file) {
		t.Fatal("did not checkpoint a settled conversation")
	}
	writeSession(t, filepath.Join(dir, "newer.jsonl"), "must not resume")
	if _, err := transcript.openConversation(hello, false); err == nil {
		t.Fatal("reused native state without a resume grant")
	}
	if resume, err := transcript.openConversation(hello, true); err != nil || resume != file {
		t.Fatalf("resume: %q %v", resume, err)
	}
	old := hello
	old.Generation = "older"
	if _, err := transcript.openConversation(old, true); err == nil {
		t.Fatal("another generation reopened the file")
	}
	writeSession(t, file, "truncated")
	if _, err := transcript.openConversation(hello, true); err == nil {
		t.Fatal("resumed changed state")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := transcript.openConversation(hello, true); err == nil {
		t.Fatal("resumed another file after state loss")
	}
}

func TestRunConversationOverHTTP2(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy} {
		t.Run(string(adapter), func(t *testing.T) { testConversation(t, adapter) })
	}
}

func testConversation(t *testing.T, adapter contract.Harness) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	hello := workerHello()
	checkout := t.TempDir()
	tools := compute.New(nil).Bind(contract.ToolScope{Dir: checkout})
	model := pigtest.NewModel([]pigtest.Block{{Tool: "read", Input: `{"path":"sample.txt"}`}}, []pigtest.Block{{Text: "first answer"}}, []pigtest.Block{{Text: "second answer"}})
	prompts := []string{"first task", "second task"}
	answers := []string{"first answer", "second answer"}
	start := RunConversation
	if adapter == contract.HarnessAgy {
		t.Setenv(fakeagent.EnvVar, "1")
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		account := t.TempDir()
		writeFakeAgyToken(t, account)
		start = func(ctx context.Context, link *http.Client) error {
			return runConversation(ctx, link, binary, account, "127.0.0.1:1")
		}
		hello.Harness = adapter
		hello.Model = contract.ModelChoice{Provider: contract.ModelProviderGoogle, ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow}
		prompts[1] = "sandbox-image"
		answers = []string{"ok", "image seen"}
		file, err := os.Create(filepath.Join(checkout, "sample.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		if err := jpeg.Encode(file, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
			t.Fatal(err)
		}
		file.Close()
	} else {
		writeSession(t, filepath.Join(cwd, "sample.txt"), "wrong local file")
		writeSession(t, filepath.Join(cwd, "AGENTS.md"), "wrong local instructions")
		writeSession(t, filepath.Join(checkout, "sample.txt"), "right compute file")
	}
	messages := make(chan contract.BoxMessage, 1)
	outputs := make(chan contract.TurnOutputRequest, 2)
	var mu sync.Mutex
	var transcript []byte
	var delivered []contract.DeliverySeq
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2: %s", r.Proto)
		}
		decode := func(value any) {
			if err := json.NewDecoder(r.Body).Decode(value); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			json.NewEncoder(w).Encode(hello)
		case "/v1/box/channel":
			select {
			case <-r.Context().Done():
				return
			case msg := <-messages:
				if err := json.NewEncoder(w).Encode(msg); err != nil {
					return
				}
				if http.NewResponseController(w).Flush() != nil {
					return
				}
				// A broken channel is not a new native conversation.
				if msg.Body.(contract.TurnStart).Turn == "turn_first" {
					panic(http.ErrAbortHandler)
				}
			}
		case "/v1/compute.context":
			if r.Header.Get(contract.TurnHeader) == "" {
				t.Error("unscoped context fetch")
			}
			json.NewEncoder(w).Encode([]contract.ContextSection{{Key: "project_context", Text: "right compute instructions"}, {Key: "cwd", Text: hello.Workdir}})
		case "/v1/tool.call":
			var req contract.ToolRequest
			decode(&req)
			if req.Tool != "read" || req.Turn == "" || string(req.Turn) != r.Header.Get(contract.TurnHeader) {
				t.Error("unscoped workspace tool")
			}
			json.NewEncoder(w).Encode(tools.Call(r.Context(), req))
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.Offset != int64(len(transcript)) {
				t.Errorf("offset %d after %d bytes", req.Offset, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
		case "/v1/delivery.done":
			var req contract.DeliveryDoneRequest
			decode(&req)
			if r.Header.Get(contract.TurnHeader) == "" {
				t.Error("unscoped delivery acknowledgment")
			}
			mu.Lock()
			delivered = append(delivered, req.Delivery)
			mu.Unlock()
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			mu.Lock()
			want := 1
			if req.Turn == "turn_second" {
				want = 2
			}
			if r.Header.Get(contract.TurnHeader) != string(req.Turn) || !strings.Contains(string(transcript), req.Final) || len(delivered) != want || int(delivered[len(delivered)-1]) != want {
				t.Error("turn ended before delivery and transcript were acknowledged")
			}
			mu.Unlock()
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
			outputs <- req
		case "/v1/turn.activity", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		default:
			t.Errorf("unexpected worker route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- start(ctx, link) }()
	for i, word := range []string{"first", "second"} {
		turn := contract.TurnID("turn_" + word)
		messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: turn, Conversation: &contract.ConversationStart{Generation: hello.Generation, Recovery: "fresh worker"}, Inputs: []contract.TurnInput{{Delivery: contract.DeliverySeq(i + 1), Text: prompts[i]}}, Model: hello.Model}}
		select {
		case got := <-outputs:
			if got.Turn != turn || got.Final != answers[i] || got.Outcome != contract.TurnCompleted {
				t.Fatalf("turn: %+v", got)
			}
		case err := <-done:
			t.Fatalf("worker stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if adapter == contract.HarnessPig {
		requests := model.Requests()
		if len(requests) != 3 || !strings.Contains(requests[2].AllText(), "first answer") || strings.Count(requests[2].AllText(), "fresh worker") != 1 {
			t.Fatal("did not retain one native conversation and one recovery")
		}
		all := string(requests[0].System) + requests[2].AllText()
		declarations, _ := json.Marshal(requests[0].Tools)
		for _, want := range []string{"right compute instructions", "right compute file", hello.Workdir, "mcp__dyna__post", "transcript: read", `"name":"codemode"`} {
			if !strings.Contains(all+string(declarations), want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(all, "wrong local") || strings.Contains(all, cwd) {
			t.Error("local files or cwd reached the model")
		}
	}
}

func TestStopWhileFetchingComputeContextLeavesInputUnread(t *testing.T) {
	sink := &sinkFake{done: make(chan contract.TurnEnded, 1)}
	started := make(chan struct{})
	runner := &Runner{Harness: &harnessFake{}, Sink: sink, Context: func(ctx context.Context, turn contract.TurnID) ([]contract.ContextSection, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{Turn: "turn", Inputs: []contract.TurnInput{{Delivery: 1, Text: "test"}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "turn"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink.done:
		if got.Outcome != contract.TurnStopped || got.Cause != contract.CauseNotStarted {
			t.Fatalf("unexpected outcome: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConversationRetriesOnlyUnavailableTurnReports(t *testing.T) {
	var calls []string
	var mu sync.Mutex
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.URL.Path+":"+r.Header.Get(contract.TurnHeader))
		code := contract.ErrUnavailable
		if len(calls) > 1 {
			code = contract.ErrStale
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(contract.Error{Code: code})
	}))
	client := newClient(link)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go client.Run(ctx)
	reporter := conversationReporter{client}
	var problem apiError
	if err := reporter.TurnOutput(ctx, contract.TurnEnded{Turn: "turn", Outcome: contract.TurnCompleted}); !errors.As(err, &problem) || problem.code != contract.ErrStale {
		t.Fatalf("report: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0] != "/v1/turn.output:turn" || calls[1] != calls[0] {
		t.Fatalf("calls: %v", calls)
	}
}
