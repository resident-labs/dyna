package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Turn starts the turn and returns at once. The answer is agent.ended, which every turn sends, however it ends.
func (a *Agents) Turn(turn contract.AgentTurn) {
	ctx, running, ok := a.begin(context.Background(), turn)
	if ok {
		go a.finish(ctx, running, nil)
	}
}

type agentRecorder struct {
	mu         sync.Mutex
	generation int
	started    []contract.AgentStartedRequest
	ended      chan contract.AgentEndedRequest
}

func newAgentRecorder() *agentRecorder {
	return &agentRecorder{ended: make(chan contract.AgentEndedRequest, 8)}
}

func (r *agentRecorder) AgentDispatch(_ context.Context, req contract.AgentDispatchRequest) (contract.AgentDispatchResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return contract.AgentDispatchResponse{Conversation: contract.ConversationStart{Generation: fmt.Sprintf("%020d", r.generation+1)}, Profile: req.Turn.Profile}, nil
}

func (r *agentRecorder) AgentStarted(_ context.Context, req contract.AgentStartedRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, req)
	return nil
}

func (r *agentRecorder) AgentEnded(_ context.Context, req contract.AgentEndedRequest) error {
	if req.Abandoned {
		r.mu.Lock()
		r.generation++
		r.mu.Unlock()
	}
	r.ended <- req
	return nil
}

func (r *agentRecorder) wait(t *testing.T) contract.AgentEndedRequest {
	t.Helper()
	select {
	case ended := <-r.ended:
		return ended
	case <-time.After(30 * time.Second):
		t.Fatal("the agent never ended")
		return contract.AgentEndedRequest{}
	}
}

func requestTools(t *testing.T, r pigtest.Request) []string {
	t.Helper()
	var names []string
	for _, raw := range r.Tools {
		var tool struct {
			Name     string
			Deferred bool `json:"defer_loading"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatal(err)
		}
		// Anthropic's inert cache marker is never a callable tool.
		if tool.Name == "__pi_deferred_placeholder__" && tool.Deferred {
			continue
		}
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// A read-only agent on a real PiG session reads a file only its parent's box has, is offered exactly the read-only tools on every
// turn, resumes its conversation on the second, and cannot write: a write call has no tool to reach.
func TestAnInBoxAgentReadsTheParentsFilesAndOnlyReads(t *testing.T) {
	work, agentDir := t.TempDir(), ""
	secret := filepath.Join(work, "uncommitted.txt")
	if err := os.WriteFile(secret, []byte("only the parent's box has this"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "read", Input: `{"path":"` + secret + `"}`}}, []pigtest.Block{{Text: "it says: only the parent's box has this"}},
		[]pigtest.Block{{Tool: "write", Input: `{"path":"` + filepath.Join(work, "new.txt") + `","content":"x"}`}}, []pigtest.Block{{Text: "could not write"}},
	)
	agentDir = pigtest.AgentDir(t, model, `{"fixture":{"command":"true","exposure":"direct"}}`)
	pigtest.Packages(t, agentDir, pigtest.Package(t, pigtest.ToolExtension("package_tool", "x")))
	var models ModelsConfig // the test model's, which AgentDir wrote
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	sessions := filepath.Join(agentDir, "sessions")
	engine := newAgentRecorder()
	agents := NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
			return openAgent(ctx, agentBox{AgentDir: agentDir, Workdir: work, Core: "core"}, models, turn, dir, schema, toolCall)
		},
	})
	turn := contract.AgentTurn{ID: "call_1", Run: "wf_1", Name: "reader", Persist: true, Tools: contract.AgentReadOnlyTools, Instructions: "Read files.", Prompt: "what is in uncommitted.txt?", Turn: "turn_a", Delivery: 1,
		Profile: contract.WorkflowProfile{Name: "fast", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}
	agents.Turn(turn)
	first := engine.wait(t)
	if first.Outcome != contract.TurnCompleted || !strings.Contains(first.Final, "only the parent's box has this") || !first.Fresh || first.ID != "call_1" {
		t.Fatalf("first answer %+v", first)
	}
	turn.ID, turn.Prompt, turn.Delivery = "call_2", "write a file", 2
	agents.Turn(turn)
	second := engine.wait(t)
	if second.Fresh || second.Final != "could not write" {
		t.Fatalf("second answer %+v", second)
	}
	want := slices.Clone(contract.AgentReadOnlyTools)
	slices.Sort(want)
	for i, request := range model.Requests() {
		if got := requestTools(t, request); !slices.Equal(got, want) {
			t.Fatalf("request %d offered %v, want %v", i, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "new.txt")); err == nil {
		t.Fatal("the agent wrote a file")
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.started) != 2 || !strings.HasPrefix(engine.started[0].Transcript, "agents/"+turn.Key()+"/") || engine.started[0].Offset != 0 || engine.started[1].Transcript != engine.started[0].Transcript || engine.started[1].Offset == 0 {
		t.Fatalf("started %+v", engine.started)
	}
	if files := agents.Files(); len(files) != 1 {
		t.Fatalf("files %v", files)
	}
}

// fakeAgent is a session that makes tool calls until told to stop, or to answer.
type fakeAgent struct {
	quota     bool
	file      string
	toolCall  func()
	stopAfter int // when set, answers after this many tool calls
	mu        sync.Mutex
	steers    []string
	aborted   chan struct{}
	hold      chan struct{} // when set, the turn waits for it, or for an abort
	abortOnce sync.Once
}

func (f *fakeAgent) Start(ctx context.Context, _ contract.TurnID, _ []contract.TurnInput, _ func()) (contract.TurnEnded, error) {
	if f.quota {
		return contract.TurnEnded{Cause: contract.CauseModelFailed, Outcome: contract.TurnFailed, Error: "quota", ModelRetryAfterSeconds: 3600}, nil
	}
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-f.aborted:
			return contract.TurnEnded{Final: "partial text", Outcome: contract.TurnStopped}, nil
		}
		return contract.TurnEnded{Outcome: contract.TurnCompleted, Final: "held"}, nil
	}
	for range f.stopAfter {
		f.toolCall()
	}
	return contract.TurnEnded{Outcome: contract.TurnCompleted, Final: "done"}, nil
}
func (f *fakeAgent) Steer(_ context.Context, input contract.TurnInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steers = append(f.steers, input.Text)
	return nil
}
func (f *fakeAgent) Abort(context.Context) error {
	f.abortOnce.Do(func() { close(f.aborted) })
	return nil
}
func (f *fakeAgent) SessionFile() string { return f.file }
func (f *fakeAgent) Close() error        { return nil }

func fakeAgents(t *testing.T, make func(*fakeAgent)) (*Agents, *agentRecorder) {
	sessions := t.TempDir()
	engine := newAgentRecorder()
	return NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(_ context.Context, _ contract.AgentTurn, dir string, _ *jsonschema.Schema, toolCall func()) (agentSession, error) {
			f := &fakeAgent{file: filepath.Join(dir, "a.jsonl"), toolCall: toolCall, aborted: make2()}
			make(f)
			return f, nil
		},
	}), engine
}

func make2() chan struct{} { return make(chan struct{}) }

// Stop ends the turn and the answer carries the text so far. A second turn of the same name waits for the first.
func TestStopEndsAnAgentAndTheSameNameWaits(t *testing.T) {
	hold := make(chan struct{})
	agents, engine := fakeAgents(t, func(f *fakeAgent) { f.hold = hold })
	agents.Turn(contract.AgentTurn{ID: "one", Run: "wf_1", Name: "reader", Persist: true})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		engine.mu.Lock()
		running := len(engine.started)
		engine.mu.Unlock()
		if running == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first agent never started")
		}
	}
	agents.Turn(contract.AgentTurn{ID: "two", Run: "wf_1", Name: "reader", Persist: true})
	select {
	case ended := <-engine.ended:
		t.Fatalf("an agent ended before it was stopped or released: %+v", ended)
	case <-time.After(200 * time.Millisecond):
	}
	agents.Stop("one")
	if ended := engine.wait(t); ended.ID != "one" || ended.Outcome != contract.TurnStopped || ended.Final != "partial text" {
		t.Fatalf("stopped agent %+v", ended)
	}
	close(hold)
	if ended := engine.wait(t); ended.ID != "two" || ended.Outcome != contract.TurnCompleted {
		t.Fatalf("the waiting agent %+v", ended)
	}
	agents.Stop("two") // an ended agent is gone: no panic, nothing to stop
}

// A turn that passes its deadline is ended by the box itself, with the text it had, whether or not the engine is there to stop it.
func TestAnAgentTurnEndsAtItsDeadline(t *testing.T) {
	agents, engine := fakeAgents(t, func(f *fakeAgent) { f.hold = make(chan struct{}) })
	agents.Turn(contract.AgentTurn{ID: "late", Run: "wf_1", Name: "reader", Persist: true, TimeoutMS: 100})
	ended := engine.wait(t)
	if ended.Outcome != contract.TurnStopped || ended.Final != "partial text" || !strings.Contains(ended.Error, "ran out of time") {
		t.Fatalf("ended %+v", ended)
	}
}

// A stop while the model is streaming keeps what it had streamed: the turn settles after the abort, and the text is taken then.
func TestStoppingAStreamingAgentKeepsItsPartialAnswer(t *testing.T) {
	streaming := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial answer\"}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case streaming <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	agentDir := pigtest.AgentDir(t, pigtest.NewModel(), "")
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	provider := models.Providers["anthropic"]
	provider.BaseURL = server.URL
	models.Providers["anthropic"] = provider
	sessions := filepath.Join(agentDir, "sessions")
	engine := newAgentRecorder()
	agents := NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
			return openAgent(ctx, agentBox{AgentDir: agentDir, Workdir: t.TempDir(), Core: "core"}, models, turn, dir, schema, toolCall)
		},
	})
	agents.Turn(contract.AgentTurn{ID: "call_1", Run: "wf_1", Name: "reader", Persist: true, Tools: contract.AgentReadOnlyTools, Prompt: "hi", Turn: "turn_a", Delivery: 1,
		Profile: contract.WorkflowProfile{Name: "fast", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}})
	select {
	case <-streaming:
	case <-time.After(10 * time.Second):
		t.Fatal("the model never streamed")
	}
	time.Sleep(200 * time.Millisecond) // the stream's first text has reached the session
	agents.Stop("call_1")
	if ended := engine.wait(t); ended.Outcome != contract.TurnStopped || ended.Final != "partial answer" {
		t.Fatalf("ended %+v", ended)
	}
}

// blockedAbort is a session whose Abort waits for it to be idle, which it never is until released.
type blockedAbort struct {
	*fakeAgent
	entered, release chan struct{}
	once             sync.Once
}

func (s *blockedAbort) Abort(ctx context.Context) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.fakeAgent.Abort(ctx)
}

// A stop whose Abort never returns still ends the turn within the settle bound, and frees the name for the next turn.
func TestAStopWhoseAbortBlocksStillEndsTheTurnAndFreesTheName(t *testing.T) {
	was := agentSettleFor(100 * time.Millisecond)
	defer agentSettleFor(was)
	sessions := t.TempDir()
	blocked := &blockedAbort{fakeAgent: &fakeAgent{file: filepath.Join(sessions, "a.jsonl"), aborted: make(chan struct{}), hold: make(chan struct{})}, entered: make(chan struct{}), release: make(chan struct{})}
	defer close(blocked.release)
	engine := newAgentRecorder()
	opened := 0
	agents := NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(context.Context, contract.AgentTurn, string, *jsonschema.Schema, func()) (agentSession, error) {
			opened++
			if opened == 1 {
				return blocked, nil
			}
			return &fakeAgent{file: filepath.Join(sessions, "b.jsonl"), aborted: make(chan struct{}), hold: func() chan struct{} { c := make(chan struct{}); close(c); return c }()}, nil
		},
	})
	agents.Turn(contract.AgentTurn{ID: "stuck", Run: "wf_1", Name: "reader", Persist: true})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		engine.mu.Lock()
		running := len(engine.started)
		engine.mu.Unlock()
		if running == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent never started")
		}
	}
	agents.Stop("stuck")
	<-blocked.entered
	if ended := engine.wait(t); ended.ID != "stuck" || ended.Outcome != contract.TurnStopped {
		t.Fatalf("the stuck agent ended %+v", ended)
	}
	agents.Turn(contract.AgentTurn{ID: "next", Run: "wf_1", Name: "reader", Persist: true})
	if ended := engine.wait(t); ended.ID != "next" || ended.Outcome != contract.TurnCompleted {
		t.Fatalf("the next agent ended %+v", ended)
	}
}

// unsettled is a session whose turn, Abort and Close all wait for release, as a stuck one does.
type unsettled struct {
	*fakeAgent
	release chan struct{}
}

func (s *unsettled) Start(context.Context, contract.TurnID, []contract.TurnInput, func()) (contract.TurnEnded, error) {
	<-s.release
	return contract.TurnEnded{Outcome: contract.TurnStopped}, nil
}
func (s *unsettled) Abort(context.Context) error { <-s.release; return nil }
func (s *unsettled) Close() error                { <-s.release; return nil }

// When a turn gives up on a session that will not settle, the name is freed but the conversation is not: the next persistent turn starts
// a new one in a folder of its own, so the old session's late writes, which PiG makes by reopening its file's path, and the new turn's
// never share a file.
func TestAnAbandonedConversationIsNotResumedByTheNextTurn(t *testing.T) {
	was := agentSettleFor(30 * time.Millisecond)
	defer agentSettleFor(was)
	sessions := t.TempDir()
	folder := filepath.Join(sessions, "agents", (contract.AgentTurn{Run: "wf_1", Name: "reader", Persist: true}).Key())
	old := filepath.Join(folder, "00000000000000000001")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(old, "existing.jsonl")
	if err := os.WriteFile(file, []byte("existing conversation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := &unsettled{fakeAgent: &fakeAgent{file: file, aborted: make(chan struct{})}, release: make(chan struct{})}
	defer close(first.release)
	engine := newAgentRecorder()
	var opens atomic.Int32
	type opened struct {
		dir   string
		found []string
	}
	reopened := make(chan opened, 2)
	agents := NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(_ context.Context, _ contract.AgentTurn, dir string, _ *jsonschema.Schema, _ func()) (agentSession, error) {
			found, _ := filepath.Glob(filepath.Join(dir, "*.jsonl")) // how pig.Open picks the conversation it resumes
			reopened <- opened{dir, found}
			if opens.Add(1) == 1 {
				return first, nil
			}
			done := make(chan struct{})
			close(done)
			return &fakeAgent{file: filepath.Join(dir, "new.jsonl"), hold: done, aborted: make(chan struct{})}, nil
		},
	})
	agents.Turn(contract.AgentTurn{ID: "one", Run: "wf_1", Name: "reader", Persist: true, TimeoutMS: 50})
	if got := <-reopened; got.dir != old || len(got.found) != 1 {
		t.Fatalf("the first turn did not resume the conversation on disk: %+v", got)
	}
	if ended := engine.wait(t); ended.Outcome != contract.TurnStopped || ended.Fresh {
		t.Fatalf("first %+v", ended)
	}
	agents.Turn(contract.AgentTurn{ID: "two", Run: "wf_1", Name: "reader", Persist: true})
	second := engine.wait(t)
	got := <-reopened
	if got.dir == old || len(got.found) != 0 || !second.Fresh {
		t.Fatalf("the next turn opened %+v, fresh=%v: it must start its own conversation", got, second.Fresh)
	}
	// The old session writes late, through the path it holds.
	late, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := late.WriteString("late write\n"); err != nil {
		t.Fatal(err)
	}
	late.Close()
	if data, _ := os.ReadFile(file); !strings.Contains(string(data), "late write") {
		t.Fatal("the late write did not land in the old conversation")
	}
	if found, _ := filepath.Glob(filepath.Join(folder, "*.jsonl")); len(found) != 0 {
		t.Fatalf("a late write recreated a file outside any conversation: %v", found)
	}
	if found, _ := filepath.Glob(filepath.Join(got.dir, "*.jsonl")); len(found) != 0 {
		t.Fatalf("the old session's late write reached the new conversation: %v", found)
	}
}

func TestARestartedBoxKeepsEveryGenerationButAbandonedOnes(t *testing.T) {
	sessions := t.TempDir()
	folder := filepath.Join(sessions, "agents", (contract.AgentTurn{Run: "wf_1", Name: "reader", Persist: true}).Key())
	for _, generation := range []string{"01", "02", "03", "04"} {
		if err := os.MkdirAll(filepath.Join(folder, generation), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, generation, "a.jsonl"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(folder, "04", abandonedMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	NewAgents(context.Background(), AgentsConfig{Sessions: sessions})
	kept, _ := filepath.Glob(filepath.Join(folder, "*"))
	if len(kept) != 3 || filepath.Base(kept[0]) != "01" || filepath.Base(kept[2]) != "03" {
		t.Fatalf("kept %v, want generations 01, 02 and 03", kept)
	}
}

func TestOneShotAgentReleasesItsFolderAndNameAfterSync(t *testing.T) {
	a, _ := fakeAgents(t, func(f *fakeAgent) {
		f.stopAfter = 1
		if err := os.WriteFile(f.file, []byte("x\n"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	turn := contract.AgentTurn{ID: "a", Run: "run"}
	if result := a.Do(context.Background(), turn, nil); result.Outcome != contract.TurnCompleted {
		t.Fatal(result)
	}
	if files, err := os.ReadDir(filepath.Join(a.config.Sessions, "agents")); err != nil || len(files) != 0 || len(a.names) != 0 {
		t.Fatalf("left %v %v: %v", files, a.names, err)
	}
}

func (*agentRecorder) AgentControl(context.Context, contract.AgentControlRequest) error { return nil }

type remoteAgentEngine struct {
	*agentRecorder
	dispatched chan contract.AgentTurn
	controls   chan contract.AgentControlRequest
	done       chan struct{}
}

func (e *remoteAgentEngine) AgentDispatch(ctx context.Context, req contract.AgentDispatchRequest) (contract.AgentDispatchResponse, error) {
	e.dispatched <- req.Turn
	select {
	case <-ctx.Done():
		return contract.AgentDispatchResponse{}, ctx.Err()
	case <-e.done:
		return contract.AgentDispatchResponse{Result: &contract.AgentEndedRequest{ID: req.Turn.ID, Outcome: contract.TurnStopped, Final: "partial"}}, nil
	}
}
func (e *remoteAgentEngine) AgentControl(ctx context.Context, req contract.AgentControlRequest) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case e.controls <- req:
		return nil
	}
}
func TestRemoteAgentHoldsSteersAndNeverOpensALocalModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	engine := &remoteAgentEngine{agentRecorder: newAgentRecorder(), dispatched: make(chan contract.AgentTurn, 1), controls: make(chan contract.AgentControlRequest), done: make(chan struct{})}
	agents := NewAgents(ctx, AgentsConfig{Engine: engine, Sessions: t.TempDir()})
	turn := contract.AgentTurn{ID: "node-1", Name: "research", Run: "run", Prompt: "question"}
	result := make(chan contract.AgentEndedRequest, 1)
	go func() { result <- agents.Do(ctx, turn, func() string { return "held steer" }) }()
	select {
	case sent := <-engine.dispatched:
		if !strings.Contains(sent.Prompt, "held steer") {
			t.Fatal(sent)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	agents.Steer(ctx, turn.ID, "early")
	agents.RemoteReady(turn.ID)
	receive := func() contract.AgentControlRequest {
		select {
		case control := <-engine.controls:
			return control
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return contract.AgentControlRequest{}
		}
	}
	if got := receive(); got.Text != "early" {
		t.Fatal(got)
	}
	agents.Stop(turn.ID)
	if got := receive(); !got.Stop {
		t.Fatal(got)
	}
	close(engine.done)
	if got := <-result; got.Final != "partial" || len(engine.ended) != 0 {
		t.Fatalf("result %+v extra ends %d", got, len(engine.ended))
	}
}

func TestLostAgentDispatchRetiresTheAttemptWithoutReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	engine := &remoteAgentEngine{agentRecorder: newAgentRecorder(), dispatched: make(chan contract.AgentTurn, 1)}
	agents := NewAgents(ctx, AgentsConfig{Engine: engine, Sessions: t.TempDir()})
	turn := contract.AgentTurn{ID: "interrupted", Name: "research", Run: "run", Persist: true, Prompt: "question"}
	result := make(chan contract.AgentEndedRequest, 1)
	go func() { result <- agents.Do(ctx, turn, nil) }()
	select {
	case <-engine.dispatched:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The engine went away before Ready. The dispatch may have committed.
	agents.Stop(turn.ID)
	select {
	case got := <-result:
		if !got.Abandoned || got.Outcome != contract.TurnStopped || len(engine.dispatched) != 0 || len(engine.ended) != 1 {
			t.Fatalf("answer %+v repeated dispatches %d ends %d", got, len(engine.dispatched), len(engine.ended))
		}
		if recorded := <-engine.ended; recorded.ID != turn.ID || !recorded.Abandoned {
			t.Fatal(recorded)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestLocalWorkflowGitHubReadNeedsExplicitGrant(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "github_read", Input: `{"tool":"list_branches","arguments":{"owner":"o","repo":"r"}}`}}, []pigtest.Block{{Text: "done"}})
	dir := pigtest.AgentDir(t, model, "")
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(dir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("model fixture", err)
	}
	box := agentBox{AgentDir: dir, Workdir: t.TempDir(), Core: "core", GitHub: conversationClient(t, fixtureGitHubRead(t, "attempt"))}
	turn := workflowTurn("attempt", "list branches")
	for _, tools := range [][]string{nil, {}, {"read", "+bash"}, {"read", "codemode"}} {
		turn.Tools = tools
		if _, err := openAgent(t.Context(), box, models, turn, t.TempDir(), nil, func() {}); err == nil {
			t.Fatalf("accepted malformed grant: %v", tools)
		}
	}
	turn.Tools = contract.AgentReadOnlyTools
	h, err := openAgent(t.Context(), box, models, turn, t.TempDir(), nil, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Start(t.Context(), "attempt", []contract.TurnInput{{Text: turn.Prompt}}, func() {}); err != nil {
		t.Fatal(err)
	}
	requests := model.Requests()
	if len(requests) != 2 || !strings.Contains(requests[1].AllText(), "fixture-branch") || !strings.Contains(requests[1].AllText(), "outside source=") {
		t.Fatalf("no marked GitHub result: %v", requests)
	}
	if got := requestTools(t, requests[0]); !slices.Equal(got, []string{"find", "github_read", "grep", "ls", "read"}) {
		t.Fatal(got)
	}
}

func TestAgentReportsQuotaResetWithTheFailure(t *testing.T) {
	agents, engine := fakeAgents(t, func(f *fakeAgent) { f.quota = true })
	agents.Turn(contract.AgentTurn{ID: "denied", Run: "wf_1", Name: "reader", Persist: true})
	if ended := engine.wait(t); ended.Outcome != contract.TurnFailed || ended.Error != "quota" || ended.ModelRetryAfterSeconds != 3600 {
		t.Fatal(ended)
	}
}
