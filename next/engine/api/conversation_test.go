package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// conversationService is the engine behind a conversation's stream. Its embedded Service is nil, so a route that reaches any
// method it does not define panics the test.
type conversationService struct {
	Service
	mu       sync.Mutex
	callers  []contract.Principal
	appended []string
	posts    []contract.AgentPostRequest
	github   []string // the bodies GitHub's tools read
	handoffs []contract.HandoffResultRequest
}

func (s *conversationService) record(c contract.Principal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callers = append(s.callers, c)
}

func (s *conversationService) TurnActivity(_ context.Context, c contract.Principal, _ contract.TurnActivityRequest) (contract.TurnActivityResponse, *contract.Error) {
	s.record(c)
	return contract.TurnActivityResponse{}, nil
}

func (s *conversationService) BoxNotice(_ context.Context, c contract.Principal, _ contract.BoxNoticeRequest) (contract.BoxNoticeResponse, *contract.Error) {
	s.record(c)
	return contract.BoxNoticeResponse{}, nil
}

func (s *conversationService) TranscriptAppend(_ context.Context, c contract.Principal, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, *contract.Error) {
	s.record(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appended = append(s.appended, req.Path)
	return contract.TranscriptAppendResponse{AckedOffset: req.Offset + int64(len(req.Bytes))}, nil
}

func (s *conversationService) HandoffResult(_ context.Context, c contract.Principal, req contract.HandoffResultRequest) (contract.HandoffResultResponse, *contract.Error) {
	s.record(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handoffs = append(s.handoffs, req)
	return contract.HandoffResultResponse{}, nil
}

func (s *conversationService) GitHubTools() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.github = append(s.github, string(body))
	})
}

// conversationEngine answers the binding checks: stale refuses every one, and turn is the only live turn.
type conversationEngine struct {
	mu        sync.Mutex
	stale     bool
	endedTask bool
	turn      contract.TurnID
	ended     contract.TurnID // a turn that already ended on the generation
	dones     []contract.TurnID
	handoff   string
	pins      []Pin
	outputs   []contract.TurnOutputRequest
	compute   []contract.ComputeCall
	agent     string
}

func (e *conversationEngine) RestoreSkills(ctx context.Context, c Conversation) ([]contract.ContextSection, *contract.Error) {
	return nil, e.CheckConversation(ctx, c, Pin{})
}

func (e *conversationEngine) RuntimeHello(ctx context.Context, c Conversation) (contract.RuntimeHello, *contract.Error) {
	if problem := e.CheckConversation(ctx, c, Pin{}); problem != nil {
		return contract.RuntimeHello{}, problem
	}
	return contract.RuntimeHello{Session: c.Session, Generation: c.Generation, Harness: contract.HarnessPig}, nil
}

func (e *conversationEngine) CheckConversation(_ context.Context, c Conversation, pin Pin) *contract.Error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pins = append(e.pins, pin)
	if e.stale || pin.Turn != "" && pin.Turn != e.turn || pin.Handoff != "" && pin.Handoff != e.handoff || pin.Output != "" && pin.Output != e.turn && pin.Output != e.ended {
		return &contract.Error{Code: contract.ErrStale, Message: "stale conversation"}
	}
	return nil
}

func (e *conversationEngine) CheckRuntimeStart(ctx context.Context, c Conversation, turn contract.TurnID) *contract.Error {
	return e.CheckConversation(ctx, c, Pin{Turn: turn})
}

func (e *conversationEngine) RuntimeChannel(ctx context.Context, c Conversation, drained contract.TurnID) (contract.TurnID, contract.TurnID, *contract.Error) {
	return "", "", e.CheckConversation(ctx, c, Pin{})
}

func (e *conversationEngine) GrantRuntimeContext(ctx context.Context, c Conversation, turn contract.TurnID) *contract.Error {
	return e.CheckConversation(ctx, c, Pin{Turn: turn})
}

func (e *conversationEngine) CheckRuntimeAdmission(context.Context, contract.SessionID) *contract.Error {
	if e.endedTask {
		return &contract.Error{Code: contract.ErrStale, Message: "task ended"}
	}
	return nil
}

func (e *conversationEngine) RuntimeTurnOutput(ctx context.Context, c Conversation, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	if problem := e.CheckConversation(ctx, c, Pin{Output: req.Turn}); problem != nil {
		return contract.TurnOutputResponse{}, problem
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if req.AwaitReplay && req.Turn == e.turn && req.Cause != contract.CauseSetupFailed {
		return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable}
	}
	e.outputs = append(e.outputs, req)
	return contract.TurnOutputResponse{}, nil
}

func (e *conversationEngine) RuntimeDeliveryDone(ctx context.Context, c Conversation, turn contract.TurnID, req contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
	if problem := e.CheckConversation(ctx, c, Pin{Turn: turn, Delivery: req.Delivery}); problem != nil {
		return contract.DeliveryDoneResponse{}, problem
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dones = append(e.dones, turn)
	return contract.DeliveryDoneResponse{}, nil
}

func (e *conversationEngine) RuntimeTool(ctx context.Context, c Conversation, req contract.ToolRequest, invoke func() ([]byte, *contract.Error)) ([]byte, *contract.Error) {
	if p := e.CheckConversation(ctx, c, Pin{Turn: req.Turn}); p != nil {
		return nil, p
	}
	return invoke()
}

// Compute answers as a box would: a tool call with its name, files with their paths, an attached input as it came.
func (e *conversationEngine) Compute(ctx context.Context, c Conversation, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	// The engine checks a room MCP call's pin itself, with the grant.
	if call.MCP != nil {
		if problem := e.CheckConversation(ctx, c, Pin{Turn: call.Turn}); problem != nil {
			return contract.ComputeAnswerRequest{}, problem
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	want := testConversation
	want.Agent = e.agent
	if c != want {
		return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrInvalid, Message: "another conversation"}
	}
	e.compute = append(e.compute, call)
	answer := contract.ComputeAnswerRequest{Attach: call.Attach, Files: map[string][]byte{}}
	if call.Context {
		answer.Context = []contract.ContextSection{{Key: contract.ContextCwd, Text: "/box/work/repo"}}
	}
	if call.Tool != nil {
		if call.Tool.Tool == "stale" {
			return answer, &contract.Error{Code: contract.ErrStale, Message: "compute was replaced"}
		}
		answer.Tool = &contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ran " + call.Tool.Tool}}}
	}
	for _, path := range call.Files {
		answer.Files[path] = []byte(path)
	}
	// A room MCP server answers a request by its ID, and a notification with nothing.
	if call.MCP != nil && strings.Contains(string(call.MCP.Body), `"id"`) {
		answer.MCP = json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":{"server":"` + call.MCP.Server + `"}}`)
	}
	return answer, nil
}

func (e *conversationEngine) lastPin() Pin {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pins) == 0 {
		return Pin{Turn: "no check"}
	}
	return e.pins[len(e.pins)-1]
}

var testConversation = Conversation{Session: "session-a", Room: "room-a", Generation: "gen-1", Workspace: "ws-1", Activation: private.Activation{Provider: contract.ProviderAnthropic, Account: "acct", Generation: 3}, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "claude-test"}}

func conversationAPI(t *testing.T) (*API, *conversationService, *conversationEngine) {
	t.Helper()
	service := &conversationService{}
	engine := &conversationEngine{turn: "turn-1", ended: "turn-0", handoff: "ask-1"}
	a := New(service, nil)
	a.SetConversations(engine)
	return a, service, engine
}

// keep is the lost callback of a stream whose channel reader never goes.
func keep(t *testing.T) func() {
	return func() { t.Error("the channel's reader went") }
}

func send(h http.Handler, method, path string, header map[string]string, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range header {
		r.Header.Set(k, v)
	}
	h.ServeHTTP(w, r)
	return w
}

func TestConversationServesOnlyItsRoutes(t *testing.T) {
	a, _, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	// A box's and an owner's routes are not a runtime's: none reaches the service (which would panic) or the binding check.
	for _, path := range []string{"/v1/box.hello", "/v1/box.compacted", "/v1/transcript.fetch", "/v1/transcript.read", "/v1/post", "/v1/goal.set", "/v1/session.start", "/v1/shell.output", "/v1/shell.job.ended", "/v1/op.submit", "/v1/hostexec.run", "/v1/agent.started", "/v1/workflow.run", "/v1/files", "/git/info/refs", contract.GitHubReadPath, "/v1/browser/sync"} {
		if w := send(h, "POST", path, nil, `{}`); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/v1/events?room=room-a", "/v1/shell/watch?session=session-a", "/v1/terminal"} {
		if w := send(h, "GET", path, nil, ""); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d %s", path, w.Code, w.Body)
		}
	}
	if len(engine.pins) != 0 {
		t.Fatalf("refused routes were checked: %v", engine.pins)
	}
}

func TestConversationNeedsACompleteBinding(t *testing.T) {
	a, _, _ := conversationAPI(t)
	for name, change := range map[string]func(*Conversation){
		"no session":    func(c *Conversation) { c.Session = "" },
		"no room":       func(c *Conversation) { c.Room = "" },
		"no generation": func(c *Conversation) { c.Generation = "" },
		"no workspace":  func(c *Conversation) { c.Workspace = "" },
		"ungoverned":    func(c *Conversation) { c.Activation = private.Activation{} },
		"no account":    func(c *Conversation) { c.Activation.Account = "" },
		"no model":      func(c *Conversation) { c.Model = contract.ModelChoice{} },
		"path":          func(c *Conversation) { c.Generation = "a/gen" },
		"parent":        func(c *Conversation) { c.Generation = ".." },
	} {
		c := testConversation
		change(&c)
		h := a.Conversation(c, make(chan contract.BoxMessage), keep(t))
		if w := send(h, "GET", contract.RuntimeHelloPath, nil, ""); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := send(a.Conversation(testConversation, nil, nil), "GET", contract.RuntimeHelloPath, nil, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("without a lost callback: %d", w.Code)
	}
	unbound := New(&conversationService{}, nil)
	if w := send(unbound.Conversation(testConversation, nil, keep(t)), "GET", contract.RuntimeHelloPath, nil, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("without an engine: %d", w.Code)
	}
}

func TestConversationHello(t *testing.T) {
	a, _, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	w := send(h, "GET", contract.RuntimeHelloPath, nil, "")
	var hello contract.RuntimeHello
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &hello) != nil || hello.Session != "session-a" || hello.Generation != "gen-1" {
		t.Fatalf("hello: %d %s", w.Code, w.Body)
	}
	engine.stale = true
	if w := send(h, "GET", contract.RuntimeHelloPath, nil, ""); w.Code != http.StatusConflict {
		t.Fatalf("stale hello: %d %s", w.Code, w.Body)
	}
}

func TestConversationCallsArePinnedToTheBinding(t *testing.T) {
	a, service, engine := conversationAPI(t)
	messages := make(chan contract.BoxMessage)
	close(messages)
	h := a.Conversation(testConversation, messages, keep(t))
	send(h, "GET", "/v1/box/channel", nil, "")
	for _, tc := range []struct {
		path, body string
		header     map[string]string
		pin        Pin
	}{
		{"/v1/turn.activity", `{"turn":"turn-1","label":"read"}`, nil, Pin{Turn: "turn-1"}},
		{"/v1/delivery.done", `{"delivery":7}`, map[string]string{contract.TurnHeader: "turn-1"}, Pin{Turn: "turn-1", Delivery: 7}},
		{"/v1/box.notice", `{"text":"no add-on"}`, nil, Pin{}},
		{"/v1/transcript.append", `{"path":"a.jsonl","offset":0,"bytes":"eA=="}`, nil, Pin{}},
		{"/v1/turn.output", `{"turn":"turn-1","outcome":"completed","model":"m","usage":{}}`, nil, Pin{Output: "turn-1"}},
		// The runtime lost the answer to a turn's output and sends it again after the turn ended.
		{"/v1/turn.output", `{"turn":"turn-0","outcome":"completed","model":"m","usage":{}}`, nil, Pin{Output: "turn-0"}},
	} {
		if w := send(h, "POST", tc.path, tc.header, tc.body); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body)
		}
		if got := engine.lastPin(); got != tc.pin {
			t.Fatalf("%s pinned %+v, want %+v", tc.path, got, tc.pin)
		}
	}
	// The principal is the binding's session, whatever the runtime could have said.
	for _, c := range service.callers {
		if c != (contract.Principal{Kind: contract.PrincipalSession, Session: "session-a"}) {
			t.Fatalf("caller %+v", c)
		}
	}
	if len(engine.outputs) != 2 || engine.outputs[0].Turn != "turn-1" || engine.outputs[1].Turn != "turn-0" {
		t.Fatalf("turn outputs %+v", engine.outputs)
	}
	if len(engine.dones) != 1 || engine.dones[0] != "turn-1" {
		t.Fatalf("deliveries done %v", engine.dones)
	}
}

func TestConversationRefusesStaleAndForeignCalls(t *testing.T) {
	a, service, engine := conversationAPI(t)
	messages := make(chan contract.BoxMessage)
	close(messages)
	h := a.Conversation(testConversation, messages, keep(t))
	send(h, "GET", "/v1/box/channel", nil, "")
	// Another turn than the live one never reaches the engine's handlers.
	for _, tc := range []struct {
		path, body string
		header     map[string]string
	}{
		{"/v1/turn.activity", `{"turn":"turn-0","label":"read"}`, nil},
		{"/v1/turn.output", `{"turn":"turn-9","outcome":"completed","model":"m","usage":{}}`, nil},
		{"/v1/delivery.done", `{"delivery":7}`, map[string]string{contract.TurnHeader: "turn-0"}},
	} {
		if w := send(h, "POST", tc.path, tc.header, tc.body); w.Code != http.StatusConflict {
			t.Fatalf("%s for another turn: %d %s", tc.path, w.Code, w.Body)
		}
	}
	// A stale generation refuses everything, the conversation-only routes too.
	engine.stale = true
	for _, tc := range []struct{ path, body string }{
		{"/v1/box.notice", `{"text":"x"}`},
		{"/v1/transcript.append", `{"path":"a.jsonl","offset":0,"bytes":"eA=="}`},
		{"/v1/delivery.done", `{"delivery":7}`},
	} {
		if w := send(h, "POST", tc.path, map[string]string{contract.TurnHeader: "turn-1"}, tc.body); w.Code != http.StatusConflict {
			t.Fatalf("stale %s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	engine.stale = false
	// A field the method does not have, such as a session or a room, is refused before any check, as is a call that names no turn
	// or delivery: an empty pin would be the conversation alone.
	before := len(engine.pins)
	for _, tc := range []struct {
		path, body string
		header     map[string]string
	}{
		{"/v1/turn.activity", `{"turn":"turn-1","label":"x","session":"session-b"}`, nil},
		{"/v1/turn.activity", `{"turn":"turn-1","label":"x"}{}`, nil},
		{"/v1/turn.activity", `null`, nil},
		{"/v1/turn.activity", `{"label":"x"}`, nil},
		{"/v1/turn.output", `{"outcome":"completed","model":"m","usage":{}}`, nil},
		{"/v1/delivery.done", `{"delivery":7}`, nil},
		{"/v1/delivery.done", `{"delivery":0}`, map[string]string{contract.TurnHeader: "turn-1"}},
		{"/v1/delivery.done", `{"delivery":-1}`, map[string]string{contract.TurnHeader: "turn-1"}},
	} {
		if w := send(h, "POST", tc.path, tc.header, tc.body); w.Code != http.StatusBadRequest {
			t.Fatalf("%s %s: %d %s", tc.path, tc.body, w.Code, w.Body)
		}
	}
	// A runtime has no shell jobs to report: compute's are the engine's to read.
	for _, body := range []string{`{"turn":"turn-1","outcome":"completed","model":"m","usage":{},"shellJobs":1}`, `{"turn":"turn-1","outcome":"completed","model":"m","usage":{},"jobs":["job-1"]}`, `{"turn":"turn-1","outcome":"completed","model":"m","usage":{},"hostJobs":["job-1"]}`} {
		if w := send(h, "POST", "/v1/turn.output", nil, body); w.Code != http.StatusBadRequest {
			t.Fatalf("jobs %s: %d %s", body, w.Code, w.Body)
		}
	}
	if len(service.callers) != 0 || len(engine.outputs) != 0 || len(engine.dones) != 0 {
		t.Fatalf("refused calls reached the engine: %v %v %v", service.callers, engine.outputs, engine.dones)
	}
	if len(engine.pins) != before {
		t.Fatalf("checks %d, want %d: a malformed body must not reach the check", len(engine.pins), before)
	}
}

func TestConversationTranscriptStaysInItsGeneration(t *testing.T) {
	a, service, _ := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	if w := send(h, "POST", "/v1/transcript.append", nil, `{"path":"main/a.jsonl","offset":0,"bytes":"eA=="}`); w.Code != http.StatusOK {
		t.Fatalf("append: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"../gen-0/a.jsonl", "/etc/passwd", "", ".."} {
		if w := send(h, "POST", "/v1/transcript.append", nil, `{"path":"`+path+`","offset":0,"bytes":"eA=="}`); w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", path, w.Code, w.Body)
		}
	}
	if len(service.appended) != 1 || service.appended[0] != "conversations/gen-1/main/a.jsonl" {
		t.Fatalf("appended %v", service.appended)
	}
}

func TestConversationModelCallsNameTheirTurnOrHandoff(t *testing.T) {
	a, _, engine := conversationAPI(t)
	var routed []Pin
	var headers []http.Header
	a.SetConversationModelRoute(func(c Conversation, pin Pin) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c != testConversation {
				t.Errorf("route for %+v", c)
			}
			routed, headers = append(routed, pin), append(headers, r.Header.Clone())
		})
	})
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	for _, header := range []map[string]string{nil, {contract.TurnHeader: "turn-1", contract.HandoffHeader: "ask-1"}} {
		if w := send(h, "POST", "/model/v1/messages", header, `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d", header, w.Code)
		}
	}
	for _, header := range []map[string]string{{contract.TurnHeader: "turn-0"}, {contract.HandoffHeader: "ask-0"}} {
		if w := send(h, "POST", "/model/v1/messages", header, `{}`); w.Code != http.StatusConflict {
			t.Fatalf("stale %v: %d", header, w.Code)
		}
	}
	if len(routed) != 0 {
		t.Fatalf("refused model calls were routed: %v", routed)
	}
	for _, header := range []map[string]string{{contract.TurnHeader: "turn-1", "X-Dyna-Eligible-Auth": "b3RoZXI", contract.WorkerHeader: "w"}, {contract.HandoffHeader: "ask-1"}} {
		if w := send(h, "POST", "/model/v1/messages", header, `{}`); w.Code != http.StatusOK {
			t.Fatalf("%v: %d %s", header, w.Code, w.Body)
		}
	}
	if len(routed) != 2 || routed[0] != (Pin{Turn: "turn-1"}) || routed[1] != (Pin{Handoff: "ask-1"}) {
		t.Fatalf("routed %+v", routed)
	}
	for _, header := range headers {
		for name := range header {
			if strings.HasPrefix(name, "X-Dyna-") {
				t.Fatalf("the route read the runtime's %s", name)
			}
		}
	}
	if got := engine.lastPin(); got != (Pin{Handoff: "ask-1"}) {
		t.Fatalf("last check %+v", got)
	}
}

// serve is a conversation's link to its stream in the test.
type serve struct{ h http.Handler }

func (s serve) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestConversationComputeCallsArePinnedToTheTurn(t *testing.T) {
	a, _, engine := conversationAPI(t)
	messages := make(chan contract.BoxMessage)
	close(messages)
	h := a.Conversation(testConversation, messages, keep(t))
	send(h, "GET", "/v1/box/channel", nil, "")
	remote := compute.NewRemote(&http.Client{Transport: serve{h}})
	ctx := context.Background()
	call := func(turn contract.TurnID, tool string) contract.ToolResult {
		return remote.Call(ctx, contract.ToolRequest{Turn: turn, Call: "toolu_1", Root: "toolu_1", Tool: tool, Args: json.RawMessage(`{}`)})
	}
	if result := call("turn-1", "bash"); result.Error != "" || result.Content[0].Text != "ran bash" {
		t.Fatalf("call %+v", result)
	}
	if err := remote.StepAside(ctx, "turn-1", contract.Interrupt{Name: "ari"}); err != nil {
		t.Fatal(err)
	}
	if files, err := remote.ReadFiles(ctx, "turn-1", []string{"/box/a.png"}); err != nil || string(files["/box/a.png"]) != "/box/a.png" {
		t.Fatalf("files %v, %v", files, err)
	}
	if stored, err := remote.Attach(ctx, "turn-1", contract.TurnInput{Text: "hi"}); err != nil || stored.Text != "hi" {
		t.Fatalf("attach %+v, %v", stored, err)
	}
	if sections, err := remote.Context(ctx, "turn-1"); err != nil || len(sections) != 1 || sections[0].Key != contract.ContextCwd {
		t.Fatalf("context %+v, %v", sections, err)
	}
	// The engine's refusal reaches the harness as its message.
	if result := call("turn-1", "stale"); result.Error != "compute was replaced" {
		t.Fatalf("refusal %+v", result)
	}
	if len(engine.compute) != 6 || engine.compute[1].StepAside.Name != "ari" || engine.compute[2].Files[0] != "/box/a.png" || engine.compute[3].Attach.Text != "hi" || !engine.compute[4].Context {
		t.Fatalf("calls %+v", engine.compute)
	}
	for _, c := range engine.compute {
		if c.Turn != "turn-1" || c.Workspace != "" || c.ID != "" {
			t.Fatalf("call %+v", c)
		}
	}
	// A call for another turn, without one, or naming another than its pin never reaches compute.
	if result := call("turn-0", "bash"); !strings.Contains(result.Error, "stale") {
		t.Fatalf("another turn: %+v", result)
	}
	for _, path := range []string{"/v1/tool.call", "/v1/tool.step_aside", "/v1/compute.files", "/v1/compute.attach", "/v1/compute.context"} {
		if w := send(h, "POST", path, nil, `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("%s without a turn: %d", path, w.Code)
		}
	}
	turn := map[string]string{contract.TurnHeader: "turn-1"}
	for path, body := range map[string]string{"/v1/tool.call": `{"turn":"turn-0","call":"toolu_2","tool":"bash"}`, "/v1/compute.files": `{"paths":[]}`, "/v1/compute.context": `{"section":"x"}`} {
		if w := send(h, "POST", path, turn, body); w.Code == http.StatusOK {
			t.Fatalf("%s %s: %d", path, body, w.Code)
		}
	}
	if len(engine.compute) != 6 {
		t.Fatalf("refused calls reached compute: %+v", engine.compute[6:])
	}
}

// sessionListService answers a session list, so a runtime's Dyna tool call has a method to reach.
type sessionListService struct{ *conversationService }

func (s sessionListService) SessionList(_ context.Context, c contract.Principal, req contract.SessionListRequest) (contract.SessionListResponse, *contract.Error) {
	s.record(c)
	if req.Room != testConversation.Room {
		return contract.SessionListResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "room " + string(req.Room)}
	}
	return contract.SessionListResponse{Sessions: []contract.SessionSummary{{Name: "child"}}}, nil
}

// A runtime's Dyna tool call runs in the engine as its session, pinned to its turn; only one that reads the session's files goes
// to compute, as the runtime sent it.
func TestConversationDynaToolsRunInTheEngine(t *testing.T) {
	service := &conversationService{}
	engine := &conversationEngine{turn: "turn-1", ended: "turn-0"}
	a := New(sessionListService{service}, nil)
	a.SetConversations(engine)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	remote := compute.NewRemote(&http.Client{Transport: serve{h}})
	call := func(turn contract.TurnID, tool, args string) contract.ToolResult {
		return remote.Call(context.Background(), contract.ToolRequest{Turn: turn, Call: "call_1", Root: "toolu_1", Tool: tool, Args: json.RawMessage(args)})
	}
	if result := call("turn-1", "mcp__dyna__session", `{"action":"list"}`); result.Error != "" || result.IsError || !strings.Contains(result.Content[0].Text, `"child"`) {
		t.Fatalf("session list: %+v", result)
	}
	if want := (contract.Principal{Kind: contract.PrincipalSession, Session: testConversation.Session}); len(service.callers) != 1 || service.callers[0] != want {
		t.Fatalf("ran as %+v, want %+v", service.callers, want)
	}
	if result := call("turn-0", "mcp__dyna__session", `{"action":"list"}`); !result.IsError || len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "stale") || len(service.callers) != 1 {
		t.Fatalf("another turn: %+v, callers %+v", result, service.callers)
	}
	if len(engine.compute) != 0 {
		t.Fatalf("an engine call reached compute: %+v", engine.compute)
	}
	post := `{"text":"look","paths":["/box/shared/a.png"]}`
	if result := call("turn-1", "mcp__dyna__post", post); result.Error != "" || result.Content[0].Text != "ran mcp__dyna__post" {
		t.Fatalf("a post with a file: %+v", result)
	}
	if len(engine.compute) != 1 || engine.compute[0].Tool.Call != "call_1" || engine.compute[0].Tool.Root != "toolu_1" || string(engine.compute[0].Tool.Args) != post {
		t.Fatalf("the post went to compute as %+v", engine.compute)
	}
}

// A call is checked once its body is read: a write whose upload outlasts its turn never reaches compute.
func TestConversationComputeIsCheckedAfterTheBodyArrives(t *testing.T) {
	a, _, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	body, upload := io.Pipe()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest("POST", "/v1/tool.call", body)
		r.Header.Set(contract.TurnHeader, "turn-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		done <- w
	}()
	if _, err := upload.Write([]byte(`{"turn":"turn-1","call":"toolu_1","tool":"write","args":{"path":"a","content":"`)); err != nil {
		t.Fatal(err)
	}
	// The turn ends while the body is on its way.
	engine.mu.Lock()
	engine.turn = "turn-2"
	engine.mu.Unlock()
	if _, err := upload.Write([]byte(`x"}}`)); err != nil {
		t.Fatal(err)
	}
	upload.Close()
	if w := <-done; w.Code != http.StatusConflict {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(engine.compute) != 0 {
		t.Fatalf("a call of an ended turn reached compute: %+v", engine.compute)
	}
}

func TestConversationGitHubToolCallsNeedTheTurn(t *testing.T) {
	a, service, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	turn := map[string]string{contract.TurnHeader: "turn-1"}
	// Starting a session and listing tools need only the live conversation.
	for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, `[{"jsonrpc":"2.0","id":2,"method":"tools/list"},{"jsonrpc":"2.0","id":3,"method":"ping"}]`} {
		if w := send(h, "POST", "/github/", nil, body); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		if got := engine.lastPin(); got != (Pin{}) {
			t.Fatalf("%s pinned %+v", body, got)
		}
	}
	// Anything else needs the live turn, in a batch too.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_me"}}`,
		`[{"jsonrpc":"2.0","id":5,"method":"tools/list"},{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get_me"}}]`,
		`{"jsonrpc":"2.0","id":7,"result":{}}`,
	} {
		if w := send(h, "POST", contract.GitHubAgyPath, nil, body); w.Code != http.StatusBadRequest {
			t.Fatalf("%s without a turn: %d %s", body, w.Code, w.Body)
		}
		if w := send(h, "POST", contract.GitHubAgyPath, map[string]string{contract.TurnHeader: "turn-0"}, body); w.Code != http.StatusConflict {
			t.Fatalf("%s for another turn: %d %s", body, w.Code, w.Body)
		}
		if w := send(h, "POST", contract.GitHubAgyPath, turn, body); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	for _, body := range []string{``, `null`, `[]`, `[null]`, `{`, `"tools/call"`, `{"jsonrpc":"2.0","id":8,"method":"ping","Method":"tools/call"}`, `{"jsonrpc":"2.0","id":8,"method":"ping","extra":1}`} {
		if w := send(h, "POST", "/github/", turn, body); w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", body, w.Code, w.Body)
		}
	}
	// What the tools read is what was checked: a repeated method key reaches them once, as the check read it.
	service.github = nil
	if w := send(h, "POST", "/github/", nil, `{"jsonrpc":"2.0","id":9,"method":"tools/call","method":"ping"}`); w.Code != http.StatusOK {
		t.Fatalf("repeated key: %d %s", w.Code, w.Body)
	}
	if len(service.github) != 1 || strings.Count(service.github[0], `"method"`) != 1 || !strings.Contains(service.github[0], `"method":"ping"`) {
		t.Fatalf("the tools read %v", service.github)
	}
	engine.stale = true
	if w := send(h, "POST", "/github/", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); w.Code != http.StatusConflict {
		t.Fatalf("stale list: %d", w.Code)
	}
}

// A room MCP server is reached like GitHub's tools: starting a session and listing the tools is the conversation's, anything
// else the live turn's, and the box's answer goes back as it came. Nothing streams and no session is issued.
func TestConversationRoomMCPCallsNeedTheTurn(t *testing.T) {
	a, _, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	path := contract.RuntimeMCPPath + "room/"
	turn := map[string]string{contract.TurnHeader: "turn-1"}
	call := func() contract.ComputeCall {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return engine.compute[len(engine.compute)-1]
	}
	// A bootstrap body goes to compute outside any turn, even one that names it.
	for _, header := range []map[string]string{nil, turn} {
		w := send(h, "POST", path, header, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != `{"jsonrpc":"2.0","id":1,"result":{"server":"room"}}` || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("initialize: %d %v %s", w.Code, w.Header(), w.Body)
		}
		if got := call(); got.Turn != "" || got.MCP.Server != "room" || engine.lastPin() != (Pin{}) {
			t.Fatalf("initialize went as %+v pinned %+v", got, engine.lastPin())
		}
	}
	if w := send(h, "POST", path, nil, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Fatalf("a notification: %d %s", w.Code, w.Body)
	}
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo"}}`
	if w := send(h, "POST", path, nil, body); w.Code != http.StatusBadRequest {
		t.Fatalf("a tool call without its turn: %d %s", w.Code, w.Body)
	}
	if w := send(h, "POST", path, map[string]string{contract.TurnHeader: "turn-0"}, body); w.Code != http.StatusConflict {
		t.Fatalf("a tool call of another turn: %d %s", w.Code, w.Body)
	}
	if w := send(h, "POST", path, turn, body); w.Code != http.StatusOK {
		t.Fatalf("a tool call: %d %s", w.Code, w.Body)
	}
	if got := call(); got.Turn != "turn-1" || !strings.Contains(string(got.MCP.Body), `"method":"tools/call"`) || engine.lastPin() != (Pin{Turn: "turn-1"}) {
		t.Fatalf("the tool call went as %+v", got)
	}
	// One message a request: a batch, of bootstrap methods too, never reaches compute.
	sent := len(engine.compute)
	for _, bad := range []string{``, `[]`, `{"jsonrpc":"2.0","id":3,"method":"ping","Method":"tools/call"}`, `[{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo"}}]`, `[{"jsonrpc":"2.0","id":3,"method":"ping"}]`} {
		if w := send(h, "POST", path, turn, bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", bad, w.Code, w.Body)
		}
	}
	if len(engine.compute) != sent {
		t.Fatal("a refused body reached compute")
	}
	for _, method := range []string{"GET", "DELETE"} {
		if w := send(h, method, path, turn, ""); w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d", method, w.Code)
		}
	}
	engine.stale = true
	if w := send(h, "POST", path, nil, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`); w.Code != http.StatusConflict {
		t.Fatalf("a stale list: %d", w.Code)
	}
}

func TestConversationHasNoAgyExitYet(t *testing.T) {
	a, _, engine := conversationAPI(t)
	agy := testConversation
	agy.Activation.Provider = contract.ProviderAgy
	if w := send(a.Conversation(agy, nil, keep(t)), "POST", contract.AgyExitPath+"oauth2.googleapis.com:443", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("agy exit: %d %s", w.Code, w.Body)
	}
	if len(engine.pins) != 0 {
		t.Fatalf("checked %v", engine.pins)
	}
}

func TestConversationChannelHasOneReader(t *testing.T) {
	a, _, engine := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 1)
	gone := make(chan struct{}, 2)
	server := httptest.NewServer(a.Conversation(testConversation, messages, func() { gone <- struct{}{} }))
	defer server.Close()
	first, err := http.Get(server.URL + "/v1/box/channel")
	if err != nil {
		t.Fatal(err)
	}
	messages <- contract.BoxMessage{Body: contract.TurnStop{Reason: "stop"}}
	line, err := bufio.NewReader(first.Body).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var got contract.BoxMessage
	if err := json.Unmarshal(line, &got); err != nil || got.Body != (contract.TurnStop{Reason: "stop"}) {
		t.Fatalf("read %s: %v", line, err)
	}
	second, err := http.Get(server.URL + "/v1/box/channel")
	if err != nil {
		t.Fatal(err)
	}
	second.Body.Close()
	if second.StatusCode != http.StatusConflict {
		t.Fatalf("second reader: %d", second.StatusCode)
	}
	engine.stale = true
	stale, err := http.Get(server.URL + "/v1/box/channel")
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Body.Close()
	var problem contract.Error
	if stale.StatusCode != http.StatusConflict || json.NewDecoder(stale.Body).Decode(&problem) != nil || problem.Code != contract.ErrStale {
		t.Fatalf("stale reader: %d %+v", stale.StatusCode, problem)
	}
	// Refused readers went nowhere; the reader that had the channel going is what tells the engine to start over.
	select {
	case <-gone:
		t.Fatal("a refused reader ended the link")
	default:
	}
	first.Body.Close()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader's disconnect did not end the link")
	}
}

func (s *conversationService) AgentStarted(_ context.Context, c contract.Principal, req contract.AgentStartedRequest) (contract.AgentStartedResponse, *contract.Error) {
	s.record(c)
	s.appended = append(s.appended, req.Transcript)
	return contract.AgentStartedResponse{}, nil
}
func (s *conversationService) AgentEnded(_ context.Context, c contract.Principal, req contract.AgentEndedRequest) (contract.AgentEndedResponse, *contract.Error) {
	s.record(c)
	return contract.AgentEndedResponse{}, nil
}

func TestAgentConversationNeverInheritsSessionRights(t *testing.T) {
	for _, key := range []string{"wf-a", "once-a"} {
		t.Run(key, func(t *testing.T) {
			a, service, engine := conversationAPI(t)
			agent := testConversation
			agent.Agent = key
			h := a.Conversation(agent, nil, keep(t))
			pin := map[string]string{contract.TurnHeader: "turn-1"}
			for _, path := range []string{"/v1/turn.output", "/v1/delivery.done", "/v1/turn.activity", "/v1/box.notice", "/v1/agent.post", "/v1/agent.dispatch", "/v1/compute.files", "/v1/compute.attach", "/v1/tool.step_aside", "/github/", contract.GitHubAgyPath} {
				if w := send(h, "POST", path, pin, `{}`); w.Code != http.StatusNotFound {
					t.Fatalf("served %s: %d", path, w.Code)
				}
			}
			if w := send(h, "POST", "/model/v1/messages", map[string]string{contract.HandoffHeader: "ask-1"}, `{}`); w.Code != http.StatusBadRequest {
				t.Fatalf("handoff: %d", w.Code)
			}
			if w := send(h, "POST", contract.GitHubReadPath, pin, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`); w.Code != http.StatusOK {
				t.Fatalf("github: %d", w.Code)
			}
			// Its Dyna tool calls run nowhere: not through the session's methods, and not in its box.
			for _, body := range []string{`{"turn":"turn-1","call":"c1","tool":"mcp__dyna__session","args":{"action":"list"}}`, `{"turn":"turn-1","call":"c2","tool":"mcp__dyna__post","args":{"text":"x","paths":["/box/a.png"]}}`} {
				if w := send(h, "POST", "/v1/tool.call", pin, body); w.Code != http.StatusForbidden {
					t.Fatalf("%s: %d %s", body, w.Code, w.Body)
				}
			}
			for _, path := range []string{"/v1/agent.started", "/v1/agent.ended"} {
				if w := send(h, "POST", path, pin, `{"id":"other"}`); w.Code != http.StatusConflict {
					t.Fatalf("other agent: %d", w.Code)
				}
			}
			if w := send(h, "POST", "/v1/agent.started", nil, `{"id":"turn-1","transcript":"a.jsonl"}`); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
			if w := send(h, "POST", "/v1/transcript.append", nil, `{"path":"a.jsonl","bytes":"eA=="}`); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
			if w := send(h, "POST", "/v1/agent.ended", nil, `{"id":"turn-1","outcome":"completed"}`); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
			want := "agents/" + key + "/gen-1/a.jsonl"
			if len(service.appended) != 2 || service.appended[0] != want || service.appended[1] != want || engine.lastPin().Turn != "turn-1" || len(service.callers) != 3 {
				t.Fatalf("paths=%v callers=%v pin=%v", service.appended, service.callers, engine.lastPin())
			}
		})
	}
}

// brokenWriter is a runtime's channel whose link has gone: every write after the header fails.
type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("stream reset") }

func TestConversationChannelEndsTheLinkOnAFailedWrite(t *testing.T) {
	a, _, _ := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 1)
	lost := 0
	h := a.Conversation(testConversation, messages, func() { lost++ })
	messages <- contract.BoxMessage{Body: contract.TurnStop{Reason: "stop"}}
	h.ServeHTTP(brokenWriter{httptest.NewRecorder()}, httptest.NewRequest("GET", "/v1/box/channel", nil))
	if lost != 1 {
		t.Fatalf("lost %d", lost)
	}
	// The engine closing the channel is no loss.
	close(messages)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/box/channel", nil))
	if lost != 1 {
		t.Fatalf("lost %d after the engine closed the channel", lost)
	}
}

func TestConversationHandoffResultIsItsGenerationsRequest(t *testing.T) {
	a, service, engine := conversationAPI(t)
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"generation":"gen-0","request":"ask-1","summary":"s"}`, http.StatusConflict}, // another generation's
		{`{"generation":"gen-1","request":"ask-0","summary":"s"}`, http.StatusConflict}, // a request no longer outstanding
		{`{"generation":"gen-1","request":"","summary":"s"}`, http.StatusBadRequest},
		{`{"generation":"gen-1","request":"ask-1","summary":"s","session":"session-b"}`, http.StatusBadRequest},
	} {
		if w := send(h, "POST", "/v1/handoff.result", nil, tc.body); w.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body)
		}
	}
	if len(engine.pins) != 1 || engine.pins[0] != (Pin{Handoff: "ask-0"}) {
		t.Fatalf("checked %v: only the well-formed result of this generation reaches the check", engine.pins)
	}
	if w := send(h, "POST", "/v1/handoff.result", nil, `{"generation":"gen-1","request":"ask-1","summary":"s"}`); w.Code != http.StatusOK {
		t.Fatalf("result: %d %s", w.Code, w.Body)
	}
	if got := engine.lastPin(); got != (Pin{Handoff: "ask-1"}) {
		t.Fatalf("pinned %+v", got)
	}
	if len(service.handoffs) != 1 || service.handoffs[0].Request != "ask-1" || service.callers[0] != (contract.Principal{Kind: contract.PrincipalSession, Session: "session-a"}) {
		t.Fatalf("handoffs %+v, callers %+v", service.handoffs, service.callers)
	}
}

func (s *conversationService) AgentPost(_ context.Context, caller contract.Principal, req contract.AgentPostRequest) (contract.AgentPostResponse, *contract.Error) {
	s.record(caller)
	s.posts = append(s.posts, req)
	return contract.AgentPostResponse{}, nil
}

func TestAgentPostUsesItsOwnAttemptAndOnlyFilesNeedCompute(t *testing.T) {
	a, service, engine := conversationAPI(t)
	agent := testConversation
	agent.Agent = "worker"
	engine.agent = agent.Agent
	h := a.Conversation(agent, nil, keep(t))
	post := func(turn, args string, want int) {
		t.Helper()
		body := `{"turn":"` + turn + `","call":"post1","tool":"post","args":` + args + `}`
		w := send(h, "POST", "/v1/tool.call", map[string]string{contract.TurnHeader: turn}, body)
		if w.Code != want {
			t.Fatalf("post %s: %d %s", args, w.Code, w.Body)
		}
	}
	post("turn-0", `{"text":"old"}`, http.StatusConflict)
	post("turn-1", `{"text":"redirect","id":"other"}`, http.StatusBadRequest)
	post("turn-1", `{"text":"report"}`, http.StatusOK)
	if len(engine.compute) != 0 || len(service.posts) != 1 || service.posts[0].ID != "turn-1" || service.posts[0].Text != "report" || service.callers[0] != (contract.Principal{Kind: contract.PrincipalSession, Session: agent.Session}) {
		t.Fatalf("posts %+v callers %+v compute %+v", service.posts, service.callers, engine.compute)
	}
	const args = `{"text":"notes","paths":["notes.md"]}`
	post("turn-1", args, http.StatusOK)
	if len(service.posts) != 1 || len(engine.compute) != 1 || string(engine.compute[0].Tool.Args) != args {
		t.Fatalf("posts %+v compute %+v", service.posts, engine.compute)
	}
}

func TestConversationWaitsForReplayBeforeAcknowledgingOutput(t *testing.T) {
	a, _, engine := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 2)
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
	// Compute reconnected while the original worker channel was still open.
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
	h := a.Conversation(testConversation, messages, keep(t))
	server := httptest.NewServer(h)
	defer server.Close()
	output := func(want int) {
		t.Helper()
		w := send(h, "POST", "/v1/turn.output", nil, `{"turn":"turn-1","outcome":"completed"}`)
		if w.Code != want {
			t.Fatalf("output: %d %s", w.Code, w.Body)
		}
	}
	// A frame from a previous link may still be buffered in the worker.
	previous := a.Conversation(testConversation, nil, keep(t))
	if w := send(previous, "POST", "/v1/turn.output", nil, `{"turn":"turn-1","outcome":"completed"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("before channel GET: %d", w.Code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/v1/box/channel", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	d := json.NewDecoder(resp.Body)
	var m contract.BoxMessage
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if start, ok := m.Body.(contract.TurnStart); !ok || start.Turn != "turn-1" {
		t.Fatalf("unexpected frame: %+v", m)
	}
	// The preceding turn's lost ACK must neither drain nor block this replay.
	if prior := send(h, "POST", "/v1/turn.output", nil, `{"turn":"turn-0","outcome":"completed"}`); prior.Code != http.StatusOK {
		t.Fatal(prior.Body)
	}
	stop := contract.TurnStop{Turn: "turn-1"}
	messages <- contract.BoxMessage{Body: stop}
	if err := d.Decode(&m); err != nil || m.Body != stop {
		t.Fatalf("missing stop: %+v %v", m, err)
	}
	output(http.StatusServiceUnavailable)
	if err := d.Decode(&m); err != io.EOF {
		t.Fatalf("expected EOF after matching output: %v", err)
	}
	if len(engine.outputs) != 1 || engine.outputs[0].Turn != "turn-0" {
		t.Fatalf("settled before replay drained: %+v", engine.outputs)
	}
	if receipt := send(h, "POST", "/v1/delivery.done", map[string]string{contract.TurnHeader: "turn-1"}, `{"delivery":7}`); receipt.Code != http.StatusOK {
		t.Fatal(receipt.Body)
	}
	output(http.StatusServiceUnavailable)
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
	messages <- contract.BoxMessage{Body: contract.TurnSteer{Turn: "turn-1", Input: contract.TurnInput{Delivery: 8}}}
	close(messages)
	if w := send(h, "GET", "/v1/box/channel", nil, ""); w.Body.Len() != 0 {
		t.Fatalf("sent work while output is retrying: %s", w.Body)
	}
	output(http.StatusOK)
	if len(engine.outputs) != 2 {
		t.Fatalf("outputs: %+v", engine.outputs)
	}
}

func TestSetupRefusalCanSettleWhileReadingStart(t *testing.T) {
	for _, replay := range []bool{false, true} {
		a, _, engine := conversationAPI(t)
		messages := make(chan contract.BoxMessage, 1)
		h := a.Conversation(testConversation, messages, keep(t))
		if replay {
			messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
			close(messages)
			send(h, "GET", "/v1/box/channel", nil, "")
		}
		w := send(h, "POST", "/v1/turn.output", nil, `{"turn":"turn-1","outcome":"failed","cause":"setup_failed"}`)
		if w.Code != http.StatusOK || len(engine.outputs) != 1 {
			t.Fatalf("replay=%t: %d %s", replay, w.Code, w.Body)
		}
	}
}

func TestConversationDropsObsoleteStartWithoutLosingSteerOrStop(t *testing.T) {
	a, _, _ := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 3)
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-0", Replay: true}}
	messages <- contract.BoxMessage{Body: contract.TurnSteer{Input: contract.TurnInput{Delivery: 7}}}
	messages <- contract.BoxMessage{Body: contract.TurnStop{Turn: "turn-1"}}
	close(messages)
	w := send(a.Conversation(testConversation, messages, keep(t)), "GET", "/v1/box/channel", nil, "")
	d := json.NewDecoder(w.Body)
	var got contract.BoxMessage
	if err := d.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if steer, ok := got.Body.(contract.TurnSteer); !ok || steer.Input.Delivery != 7 {
		t.Fatalf("want steer, got %+v", got)
	}
	if err := d.Decode(&got); err != nil || got.Body != (contract.TurnStop{Turn: "turn-1"}) {
		t.Fatalf("want stop, got %+v: %v", got, err)
	}
}

func TestEndedTaskConversationRefusesNewWorkButNotStopOrOutput(t *testing.T) {
	a, service, engine := conversationAPI(t)
	engine.endedTask = true
	messages := make(chan contract.BoxMessage, 3)
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1"}}
	messages <- contract.BoxMessage{Body: contract.TurnSteer{}}
	stop := contract.TurnStop{Turn: "turn-1"}
	messages <- contract.BoxMessage{Body: stop}
	close(messages)
	h := a.Conversation(testConversation, messages, keep(t))
	w := send(h, "GET", "/v1/box/channel", nil, "")
	var got contract.BoxMessage
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Body != stop {
		t.Fatalf("channel: %s (%v)", w.Body, err)
	}
	turn := map[string]string{contract.TurnHeader: "turn-1"}
	if w := send(h, "POST", "/github/", turn, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`); w.Code != http.StatusConflict || len(service.github) != 0 {
		t.Fatalf("GitHub: %d %s", w.Code, w.Body)
	}
	if w := send(h, "POST", "/v1/turn.output", nil, `{"turn":"turn-1","outcome":"completed","model":"m","usage":{}}`); w.Code != http.StatusOK || len(engine.outputs) != 1 {
		t.Fatalf("output: %d %s", w.Code, w.Body)
	}
}

func TestRuntimeContextWaitsForBufferedReplay(t *testing.T) {
	a, _, _ := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 1)
	messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
	h := a.Conversation(testConversation, messages, keep(t))
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/v1/box/channel", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	d := json.NewDecoder(resp.Body)
	var m contract.BoxMessage
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := compute.NewRemote(&http.Client{Transport: serve{h}}).Context(ctx, "turn-1")
		done <- err
	}()
	if err := d.Decode(&m); err != io.EOF {
		t.Fatalf("expected drain: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("context returned before the next GET: %v", err)
	default:
	}
	close(messages)
	send(h, "GET", "/v1/box/channel", nil, "")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
