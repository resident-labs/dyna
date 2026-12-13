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
	github   []string // the bodies GitHub's tools read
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
	mu      sync.Mutex
	stale   bool
	turn    contract.TurnID
	ended   contract.TurnID // a turn that already ended on the generation
	dones   []contract.TurnID
	mcp     []string
	handoff string
	pins    []Pin
	outputs []contract.TurnOutputRequest
}

func (e *conversationEngine) RuntimeHello(_ context.Context, c Conversation) (contract.RuntimeHello, *contract.Error) {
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

func (e *conversationEngine) RuntimeTurnOutput(_ context.Context, _ Conversation, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.outputs = append(e.outputs, req)
	return contract.TurnOutputResponse{}, nil
}

func (e *conversationEngine) RuntimeMCP(context.Context, Conversation) ([]string, *contract.Error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.mcp, nil
}

func (e *conversationEngine) RuntimeDeliveryDone(_ context.Context, _ Conversation, turn contract.TurnID, _ contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dones = append(e.dones, turn)
	return contract.DeliveryDoneResponse{}, nil
}

func (e *conversationEngine) lastPin() Pin {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pins) == 0 {
		return Pin{Turn: "no check"}
	}
	return e.pins[len(e.pins)-1]
}

var testConversation = Conversation{Session: "session-a", Room: "room-a", Generation: "gen-1", Workspace: "ws-1", Activation: private.Activation{Provider: contract.ProviderAnthropic, Account: "acct", Generation: 3}}

func conversationAPI(t *testing.T) (*API, *conversationService, *conversationEngine) {
	t.Helper()
	service := &conversationService{}
	engine := &conversationEngine{turn: "turn-1", ended: "turn-0", handoff: "ask-1"}
	a := New(service, nil)
	a.SetConversations(engine)
	return a, service, engine
}

// keep is the lost callback of a stream that must lose nothing.
func keep(t *testing.T) func(contract.BoxMessage, error) {
	return func(m contract.BoxMessage, err error) { t.Errorf("lost %+v: %v", m, err) }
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
	for name, c := range map[string]Conversation{
		"no session":    {Room: "room-a", Generation: "gen-1", Workspace: "ws-1", Activation: testConversation.Activation},
		"no generation": {Session: "session-a", Room: "room-a", Workspace: "ws-1", Activation: testConversation.Activation},
		"no workspace":  {Session: "session-a", Room: "room-a", Generation: "gen-1", Activation: testConversation.Activation},
		"ungoverned":    {Session: "session-a", Room: "room-a", Generation: "gen-1", Workspace: "ws-1"},
		"no account":    {Session: "session-a", Room: "room-a", Generation: "gen-1", Workspace: "ws-1", Activation: private.Activation{Provider: contract.ProviderAnthropic, Generation: 3}},
		"path":          {Session: "session-a", Room: "room-a", Generation: "a/gen", Workspace: "ws-1", Activation: testConversation.Activation},
		"parent":        {Session: "session-a", Room: "room-a", Generation: "..", Workspace: "ws-1", Activation: testConversation.Activation},
	} {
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
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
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
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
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
	if len(engine.pins) != before+3 {
		t.Fatalf("checks %d, want %d: a malformed body must not reach the check", len(engine.pins), before+3)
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

func TestConversationComputeCallsArePinnedToTheTurn(t *testing.T) {
	a, _, _ := conversationAPI(t)
	var routed []string
	a.SetConversationComputeRoute(func(c Conversation, turn contract.TurnID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			routed = append(routed, r.URL.Path+" "+string(turn)+" "+c.Workspace)
		})
	})
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	for _, path := range conversationComputePaths {
		if w := send(h, "POST", path, nil, `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("%s without a turn: %d", path, w.Code)
		}
		if w := send(h, "POST", path, map[string]string{contract.TurnHeader: "turn-0"}, `{}`); w.Code != http.StatusConflict {
			t.Fatalf("%s for another turn: %d", path, w.Code)
		}
		if w := send(h, "POST", path, map[string]string{contract.TurnHeader: "turn-1"}, `{}`); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if len(routed) != len(conversationComputePaths) || routed[0] != "/v1/tool.call turn-1 ws-1" {
		t.Fatalf("routed %v", routed)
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
	server := httptest.NewServer(a.Conversation(testConversation, messages, keep(t)))
	defer server.Close()
	first, err := http.Get(server.URL + "/v1/box/channel")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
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
	for _, key := range []string{"advisor", "wf-a"} {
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
			if w := send(h, "POST", contract.GitHubReadPath, pin, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`); (w.Code == http.StatusOK) != (key != "advisor") {
				t.Fatalf("github: %d", w.Code)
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

func TestConversationRoomMCPIsGrantedAndPinned(t *testing.T) {
	a, _, engine := conversationAPI(t)
	engine.mcp = []string{"linear"}
	var routed []string
	a.SetConversationMCPRoute(func(c Conversation, server string, turn contract.TurnID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			routed = append(routed, server+" "+string(turn)+" "+string(body))
		})
	})
	h := a.Conversation(testConversation, make(chan contract.BoxMessage), keep(t))
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"issues"}}`
	turn := map[string]string{contract.TurnHeader: "turn-1"}
	// A server the engine did not grant, whatever the runtime asks, and a call outside the live turn, reach nothing.
	for _, tc := range []struct {
		path, body string
		header     map[string]string
		code       int
	}{
		{"/v1/mcp/other/", list, nil, http.StatusForbidden},
		{"/v1/mcp/other/", call, turn, http.StatusForbidden},
		{"/v1/mcp/linear/", call, nil, http.StatusBadRequest},
		{"/v1/mcp/linear/", call, map[string]string{contract.TurnHeader: "turn-0"}, http.StatusConflict},
		{"/v1/mcp/linear/", `{"jsonrpc":"2.0","id":3,"method":"ping","Method":"tools/call"}`, nil, http.StatusBadRequest},
	} {
		if w := send(h, "POST", tc.path, tc.header, tc.body); w.Code != tc.code {
			t.Fatalf("%s %s: %d %s", tc.path, tc.body, w.Code, w.Body)
		}
	}
	if len(routed) != 0 {
		t.Fatalf("routed %v", routed)
	}
	if w := send(h, "POST", "/v1/mcp/linear/", nil, list); w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := send(h, "POST", "/v1/mcp/linear/", turn, call); w.Code != http.StatusOK {
		t.Fatalf("call: %d %s", w.Code, w.Body)
	}
	if len(routed) != 2 || !strings.HasPrefix(routed[0], "linear  {") || !strings.HasPrefix(routed[1], "linear turn-1 {") {
		t.Fatalf("routed %q", routed)
	}
	engine.stale = true
	if w := send(h, "POST", "/v1/mcp/linear/", nil, list); w.Code != http.StatusConflict {
		t.Fatalf("stale list: %d", w.Code)
	}
}

// brokenWriter is a runtime's channel whose link has gone: every write after the header fails.
type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("stream reset") }

func TestConversationHandsBackAMessageItCouldNotWrite(t *testing.T) {
	a, _, _ := conversationAPI(t)
	messages := make(chan contract.BoxMessage, 1)
	messages <- contract.BoxMessage{Body: contract.TurnStop{Reason: "stop"}}
	var lost []contract.BoxMessage
	h := a.Conversation(testConversation, messages, func(m contract.BoxMessage, err error) {
		if err == nil {
			t.Error("lost without an error")
		}
		lost = append(lost, m)
	})
	h.ServeHTTP(brokenWriter{httptest.NewRecorder()}, httptest.NewRequest("GET", "/v1/box/channel", nil))
	if len(lost) != 1 || lost[0].Body != (contract.TurnStop{Reason: "stop"}) {
		t.Fatalf("lost %+v", lost)
	}
	// The reader is free again for the next link.
	messages <- contract.BoxMessage{Body: contract.TurnStop{Reason: "again"}}
	h.ServeHTTP(brokenWriter{httptest.NewRecorder()}, httptest.NewRequest("GET", "/v1/box/channel", nil))
	if len(lost) != 2 || lost[1].Body != (contract.TurnStop{Reason: "again"}) {
		t.Fatalf("lost %+v", lost)
	}
}
