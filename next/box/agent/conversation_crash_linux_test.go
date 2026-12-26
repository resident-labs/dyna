package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestWorkerCrashMidTurnResumesSameConversation(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
		t.Run(string(adapter), func(t *testing.T) { testCrashMidTurn(t, adapter) })
	}
}

func testCrashMidTurn(t *testing.T, adapter contract.Harness) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	hello := workerHello()
	var worker conversationWorker
	var model *pigtest.Model
	switch adapter {
	case contract.HarnessPig:
		worker = conversationWorker{adapter: contract.HarnessPig}
		model = pigtest.NewModel(
			[]pigtest.Block{{Text: "first answer"}},
			[]pigtest.Block{{Tool: "read", Input: `{"path":"note.txt"}`}},
			[]pigtest.Block{{Text: "recovered second answer"}},
			[]pigtest.Block{{Text: "third answer"}},
		)
	case contract.HarnessAgy:
		t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
		t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
		worker = fakeAgyWorker(t, &hello)
	case contract.HarnessVibe:
		t.Setenv("FAKE_VIBE", "1")
		t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
		worker = fakeVibeWorker(t, &hello)
	}
	messages := make(chan contract.BoxMessage, 4)
	outputs := make(chan contract.TurnOutputRequest, 4)
	toolEntered := make(chan struct{}, 1)
	var mu sync.Mutex
	var transcript []byte
	var toolCalls int
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			json.NewEncoder(w).Encode(hello)
		case "/v1/box/channel":
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-messages:
					if json.NewEncoder(w).Encode(msg) != nil || http.NewResponseController(w).Flush() != nil {
						return
					}
				}
			}
		case "/v1/compute.context", "/v1/turn.activity", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		case "/v1/tool.call":
			mu.Lock()
			toolCalls++
			mu.Unlock()
			select {
			case toolEntered <- struct{}{}:
			default:
			}
			// Hold the tool call until the first worker dies so the turn is interrupted mid-tool.
			<-r.Context().Done()
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if len(req.Bytes) > 0 && req.Offset != int64(len(transcript)) {
				t.Errorf("append from %d after %d bytes", req.Offset, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
		case "/v1/delivery.done":
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
			outputs <- req
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	startWorker := func(resume bool) (*runningConversation, context.CancelFunc, chan error) {
		worker.resume = resume
		run, stop := context.WithCancel(ctx)
		client := newClient(link)
		go client.Run(run)
		c, err := worker.open(run, client, hello, home, cwd)
		if err != nil {
			stop()
			t.Fatalf("open(resume=%v): %v", resume, err)
		}
		done := make(chan error, 1)
		go func() { done <- c.serve(run) }()
		return c, stop, done
	}

	// Turn 1 settles normally so the native conversation is established.
	c1, stop1, done1 := startWorker(false)
	sessionFile := c1.native.SessionFile()
	messages <- contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_first", Conversation: &contract.ConversationStart{Generation: hello.Generation, Recovery: "fresh worker"},
		Inputs: []contract.TurnInput{{Delivery: 1, Text: "say first answer"}}, Model: hello.Model,
	}}
	select {
	case got := <-outputs:
		if got.Turn != "turn_first" || got.Outcome != contract.TurnCompleted || got.Final != "first answer" {
			t.Fatalf("turn 1: %+v", got)
		}
		c1.runner.turns.Wait()
	case err := <-done1:
		t.Fatalf("worker 1 exited on turn 1: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Turn 2 gets interrupted mid-turn without parking (no idle checkpoint).
	if adapter == contract.HarnessPig {
		messages <- contract.BoxMessage{Body: contract.TurnStart{
			Turn: "turn_second", Conversation: &contract.ConversationStart{Generation: hello.Generation},
			Inputs: []contract.TurnInput{{Delivery: 2, Text: "NEVER_REPLAY_TURN_2"}}, Model: hello.Model,
		}}
		select {
		case <-toolEntered:
		case err := <-done1:
			t.Fatalf("worker 1 exited before tool: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		stop1()
		<-done1
	} else {
		stop1()
		<-done1
		// Leave the exact on-disk state of a worker killed mid-turn 2: user input
		// recorded in the mirror (unsent to engine), no final assistant reply yet.
		line := `{"type":"message","id":"crash-u2","timestamp":"2026-12-14T00:00:00Z","message":{"role":"user","deliveryId":"2","content":[{"type":"text","text":"NEVER_REPLAY_TURN_2"}]}}` + "\n"
		f, err := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(line); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
	}

	mu.Lock()
	ackedBeforeResume := len(transcript)
	mu.Unlock()
	info, err := os.Stat(sessionFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= int64(ackedBeforeResume) {
		t.Fatalf("session file did not grow past acked offset: size=%d acked=%d", info.Size(), ackedBeforeResume)
	}

	// Worker 2 resumes on the same HOME, re-syncs the unsent tail, and recovers turn 2.
	c2, stop2, done2 := startWorker(true)
	defer func() { stop2(); <-done2 }()
	if c2.native.SessionFile() != sessionFile {
		t.Fatalf("resumed different session file: %q != %q", c2.native.SessionFile(), sessionFile)
	}
	mu.Lock()
	syncedAfterOpen := len(transcript)
	mu.Unlock()
	if int64(syncedAfterOpen) != info.Size() {
		t.Fatalf("did not resync unsent tail on open: synced=%d size=%d", syncedAfterOpen, info.Size())
	}

	// Engine replays turn 2; delivery 2 is already in the file so it continues instead of replaying.
	messages <- contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_second", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 2, Text: "NEVER_REPLAY_TURN_2"}}, Model: hello.Model,
	}}
	select {
	case got := <-outputs:
		if got.Turn != "turn_second" || got.Outcome != contract.TurnCompleted || got.Final == "" {
			t.Fatalf("recovered turn 2: %+v", got)
		}
		if adapter == contract.HarnessPig && got.Final != "recovered second answer" {
			t.Fatalf("pig recovered final = %q", got.Final)
		}
		c2.runner.turns.Wait()
	case err := <-done2:
		t.Fatalf("worker 2 exited on turn 2: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Turn 3 continues on the exact same native conversation.
	messages <- contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_third", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 3, Text: "say third answer"}}, Model: hello.Model,
	}}
	select {
	case got := <-outputs:
		if got.Turn != "turn_third" || got.Outcome != contract.TurnCompleted || got.Final != "third answer" {
			t.Fatalf("turn 3: %+v", got)
		}
		c2.runner.turns.Wait()
	case err := <-done2:
		t.Fatalf("worker 2 exited on turn 3: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if adapter == contract.HarnessPig {
		mu.Lock()
		calls := toolCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("interrupted tool ran %d times, want 1", calls)
		}
		reqs := model.Requests()
		if len(reqs) != 4 {
			t.Fatalf("model requests = %d, want 4", len(reqs))
		}
		// The canceled call can still record its own error before the first worker is gone.
		if text := reqs[2].AllText(); !strings.Contains(text, "interrupted: the session restarted") && !strings.Contains(text, "context canceled") {
			t.Fatalf("continue request missing interrupted tool result: %s", reqs[2].AllText())
		}
		if strings.Count(reqs[3].AllText(), "NEVER_REPLAY_TURN_2") != 1 || !strings.Contains(reqs[3].AllText(), "first answer") {
			t.Fatalf("conversation duplicated turn 2 or lost turn 1: %s", reqs[3].AllText())
		}
	} else {
		raw, err := os.ReadFile(filepath.Join(home, "fake.log"))
		if err != nil {
			t.Fatal(err)
		}
		var methods []string
		var sid string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var msg struct {
				Method string
				Params json.RawMessage
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Method == "session/prompt" && strings.Contains(string(msg.Params), "NEVER_REPLAY_TURN_2") {
				t.Fatalf("replayed already-delivered turn 2 prompt: %s", msg.Params)
			}
			var p struct{ SessionID string }
			_ = json.Unmarshal(msg.Params, &p)
			if p.SessionID != "" {
				if sid == "" {
					sid = p.SessionID
				} else if p.SessionID != sid {
					t.Fatalf("changed native session: %q != %q", p.SessionID, sid)
				}
			}
			if msg.Method == "session/new" || msg.Method == "session/resume" || msg.Method == "session/load" || msg.Method == "session/prompt" {
				methods = append(methods, msg.Method)
			}
		}
		want := []string{"session/new", "session/prompt", "session/resume", "session/prompt", "session/prompt"}
		if adapter == contract.HarnessVibe {
			// Vibe's first session/new warms the cold catalog cache on a fresh HOME.
			want = []string{"session/new", "session/new", "session/prompt", "session/load", "session/prompt", "session/prompt"}
		}
		if !slices.Equal(methods, want) {
			t.Fatalf("ACP methods = %v, want %v", methods, want)
		}
	}
}

func TestWorkerCrashAfterAnswerDoesNotAnswerTwice(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
		t.Run(string(adapter), func(t *testing.T) { testCrashAfterAnswer(t, adapter) })
	}
}

func testCrashAfterAnswer(t *testing.T, adapter contract.Harness) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	hello := workerHello()
	var worker conversationWorker
	var model *pigtest.Model
	switch adapter {
	case contract.HarnessPig:
		worker = conversationWorker{adapter: contract.HarnessPig}
		model = pigtest.NewModel([]pigtest.Block{{Text: "first answer"}})
	case contract.HarnessAgy:
		t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
		t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
		worker = fakeAgyWorker(t, &hello)
	case contract.HarnessVibe:
		t.Setenv("FAKE_VIBE", "1")
		t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
		worker = fakeVibeWorker(t, &hello)
	}
	messages := make(chan contract.BoxMessage, 4)
	outputs := make(chan contract.TurnOutputRequest, 4)
	var mu sync.Mutex
	var transcript []byte
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			json.NewEncoder(w).Encode(hello)
		case "/v1/box/channel":
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-messages:
					if json.NewEncoder(w).Encode(msg) != nil || http.NewResponseController(w).Flush() != nil {
						return
					}
				}
			}
		case "/v1/compute.context", "/v1/turn.activity", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if len(req.Bytes) > 0 && req.Offset != int64(len(transcript)) {
				t.Errorf("append from %d after %d bytes", req.Offset, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
		case "/v1/delivery.done":
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
			outputs <- req
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	startWorker := func(resume bool) (*runningConversation, context.CancelFunc, chan error) {
		worker.resume = resume
		run, stop := context.WithCancel(ctx)
		client := newClient(link)
		go client.Run(run)
		c, err := worker.open(run, client, hello, home, cwd)
		if err != nil {
			stop()
			t.Fatalf("open(resume=%v): %v", resume, err)
		}
		done := make(chan error, 1)
		go func() { done <- c.serve(run) }()
		return c, stop, done
	}

	c1, stop1, done1 := startWorker(false)
	sessionFile := c1.native.SessionFile()
	messages <- contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_first", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 1, Text: "say first answer"}}, Model: hello.Model,
	}}
	select {
	case got := <-outputs:
		if got.Final != "first answer" {
			t.Fatalf("turn 1: %+v", got)
		}
		c1.runner.turns.Wait()
	case err := <-done1:
		t.Fatalf("worker 1 exited on turn 1: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop1()
	<-done1

	// Append a completed turn 2 (user + final assistant reply) whose turn.output never reached the engine.
	settled := `{"type":"message","id":"u2","timestamp":"2026-12-14T00:00:01Z","message":{"role":"user","deliveryId":"2","content":[{"type":"text","text":"question two"}]}}` + "\n" +
		`{"type":"message","id":"a2","timestamp":"2026-12-14T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"already answered"}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":2}}` + "\n"
	f, err := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(settled); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	c2, stop2, done2 := startWorker(true)
	defer func() { stop2(); <-done2 }()
	messages <- contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_second", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 2, Text: "question two"}}, Model: hello.Model,
	}}
	select {
	case got := <-outputs:
		if got.Turn != "turn_second" || got.Outcome != contract.TurnCompleted || got.Final != "already answered" {
			t.Fatalf("settled turn 2: %+v", got)
		}
		c2.runner.turns.Wait()
	case err := <-done2:
		t.Fatalf("worker 2 exited: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if adapter == contract.HarnessPig {
		if len(model.Requests()) != 1 {
			t.Fatalf("model called %d times, want 1 (no replay of settled turn 2)", len(model.Requests()))
		}
	} else {
		raw, err := os.ReadFile(filepath.Join(home, "fake.log"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), `"method":"session/prompt"`) != 1 {
			t.Fatalf("sent extra prompt for already-settled turn: %s", raw)
		}
	}
}

type boundResumeHarness struct {
	harnessFake
	gen        string
	bindGate   chan struct{}
	boundReady chan struct{}
	delivered  map[contract.DeliverySeq]bool
	settled    bool
	steers     []contract.DeliverySeq
}

func (h *boundResumeHarness) Generation() string { return h.gen }

func (h *boundResumeHarness) Bind(ctx context.Context, binding contract.ConversationStart) error {
	if h.boundReady != nil {
		close(h.boundReady)
	}
	if h.bindGate != nil {
		select {
		case <-h.bindGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.gen = binding.Generation
	return nil
}

func (h *boundResumeHarness) Delivered(_ context.Context, id contract.DeliverySeq) (bool, error) {
	return h.delivered[id], nil
}

func (h *boundResumeHarness) Recover(id contract.TurnID, _ []contract.TurnInput) (contract.TurnEnded, bool, error) {
	if h.settled {
		return contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted, Final: "settled"}, true, nil
	}
	return contract.TurnEnded{Turn: id}, false, nil
}

func (h *boundResumeHarness) Continue(_ context.Context, id contract.TurnID, started func()) (contract.TurnEnded, error) {
	started()
	return contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted, Final: "continued"}, nil
}

func (h *boundResumeHarness) Steer(_ context.Context, input contract.TurnInput) error {
	h.steers = append(h.steers, input.Delivery)
	return nil
}

func TestRunnerResumeDoesNotReplayOrUnreadDeliveredSteer(t *testing.T) {
	for _, settled := range []bool{false, true} {
		name := "unsettled"
		if settled {
			name = "settled"
		}
		t.Run(name, func(t *testing.T) {
			bindGate := make(chan struct{})
			boundReady := make(chan struct{})
			h := &boundResumeHarness{
				gen:        "gen-1",
				bindGate:   bindGate,
				boundReady: boundReady,
				delivered:  map[contract.DeliverySeq]bool{1: true, 2: true},
				settled:    settled,
			}
			sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
			runner := &Runner{Harness: h, Sink: sink}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{
				Turn:         "turn_1",
				Conversation: &contract.ConversationStart{Generation: "gen-1"},
				Inputs:       []contract.TurnInput{{Delivery: 1, Text: "first"}},
			}}); err != nil {
				t.Fatal(err)
			}
			<-boundReady
			// Steer arrives while opening == true, before pending/Delivered ran.
			if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnSteer{
				Queue: contract.QueueSteer,
				Input: contract.TurnInput{Delivery: 2, Text: "steer"},
			}}); err != nil {
				t.Fatal(err)
			}
			close(bindGate)
			select {
			case got := <-sink.done:
				if got.Outcome != contract.TurnCompleted {
					t.Fatalf("outcome = %+v", got)
				}
				if len(got.Unread) != 0 {
					t.Fatalf("delivered steer marked unread: %v", got.Unread)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if len(h.steers) != 0 {
				t.Fatalf("delivered steer replayed: %v", h.steers)
			}
			if !sink.acked[2] {
				t.Fatalf("missing DeliveryDone for steer: %v", sink.acked)
			}
		})
	}
}

func TestRunnerStopDuringResumeAfterDeliveryIsNotNotStarted(t *testing.T) {
	h := &boundResumeHarness{
		gen:       "gen-1",
		delivered: map[contract.DeliverySeq]bool{1: true},
	}
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	contextEntered := make(chan struct{})
	runner := &Runner{
		Harness: h,
		Sink:    sink,
		Context: func(ctx context.Context, _ contract.TurnID) ([]contract.ContextSection, error) {
			close(contextEntered)
			<-ctx.Done()
			return nil, errors.New("canceled")
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{
		Turn:         "turn_1",
		Conversation: &contract.ConversationStart{Generation: "gen-1"},
		Inputs:       []contract.TurnInput{{Delivery: 1, Text: "already delivered"}},
	}}); err != nil {
		t.Fatal(err)
	}
	<-contextEntered
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "turn_1"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink.done:
		if got.Outcome != contract.TurnStopped || got.Cause != "" {
			t.Fatalf("got %+v, want stopped with empty cause (not NotStarted)", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRunnerStopDuringOpeningKeepsNotStarted(t *testing.T) {
	bindGate := make(chan struct{})
	boundReady := make(chan struct{})
	h := &boundResumeHarness{
		gen:        "gen-1",
		bindGate:   bindGate,
		boundReady: boundReady,
		delivered:  map[contract.DeliverySeq]bool{},
	}
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	runner := &Runner{Harness: h, Sink: sink}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{
		Turn:         "turn_1",
		Conversation: &contract.ConversationStart{Generation: "gen-1"},
		Inputs:       []contract.TurnInput{{Delivery: 1, Text: "unstarted"}},
	}}); err != nil {
		t.Fatal(err)
	}
	<-boundReady
	// Stop cancels attaching while Bind (inside r.pending) is still running.
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "turn_1"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink.done:
		if got.Outcome != contract.TurnStopped || got.Cause != contract.CauseNotStarted || len(got.Unread) != 0 {
			t.Fatalf("got %+v, want stopped/CauseNotStarted with no unread", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRunnerStopDuringPartialDeliveryMarksRemainingUnread(t *testing.T) {
	h := &boundResumeHarness{
		gen:       "gen-1",
		delivered: map[contract.DeliverySeq]bool{1: true},
	}
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	contextEntered := make(chan struct{})
	runner := &Runner{
		Harness: h,
		Sink:    sink,
		Context: func(ctx context.Context, _ contract.TurnID) ([]contract.ContextSection, error) {
			close(contextEntered)
			<-ctx.Done()
			return nil, errors.New("canceled")
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{
		Turn:         "turn_1",
		Conversation: &contract.ConversationStart{Generation: "gen-1"},
		Inputs:       []contract.TurnInput{{Delivery: 1, Text: "already delivered"}, {Delivery: 2, Text: "still pending"}},
	}}); err != nil {
		t.Fatal(err)
	}
	<-contextEntered
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "turn_1"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink.done:
		if got.Outcome != contract.TurnStopped || got.Cause != "" || !slices.Equal(got.Unread, []contract.DeliverySeq{2}) {
			t.Fatalf("got %+v, want stopped with empty cause and unread=[2]", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !sink.acked[1] || sink.acked[2] {
		t.Fatalf("acked = %v, want only 1", sink.acked)
	}
}
