package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// toolService records what a session's tool call reached.
type toolService struct {
	fakeService
	who  contract.Principal
	room contract.RoomID
	op   *contract.Operation
	ask  bool
}

func (f *toolService) SessionList(_ context.Context, p contract.Principal, r contract.SessionListRequest) (contract.SessionListResponse, *contract.Error) {
	f.who, f.room = p, r.Room
	return contract.SessionListResponse{}, nil
}
func (f *toolService) QuestionAsk(context.Context, contract.Principal, contract.QuestionAskRequest) (contract.QuestionAskResponse, *contract.Error) {
	f.ask = true
	return contract.QuestionAskResponse{}, nil
}
func (f *toolService) OpSubmit(_ context.Context, p contract.Principal, r contract.OpSubmitRequest) (contract.OpSubmitResponse, *contract.Error) {
	f.who, f.op = p, &r.Operation
	return contract.OpSubmitResponse{}, nil
}

var toolConversation = private.Conversation{Session: "session-a", Room: "room-a", Generation: "gen-1", Workspace: "ws-1"}

func toolAPI(f *toolService) *API {
	a := New(f, nil)
	a.RoomName = func(contract.RoomID) contract.RoomName { return "itasca" }
	return a
}

// A runtime's tool call acts as its conversation's session, held to the session's room as its box socket holds it.
func TestAToolCallIsTheSessionInItsRoom(t *testing.T) {
	for _, body := range []string{`{}`, `{"room":"itasca"}`, `{"room":"room-a"}`} {
		f := &toolService{}
		if _, problem := toolAPI(f).sessionForward(toolConversation)(context.Background(), contract.MethodSessionList, []byte(body)); problem != nil {
			t.Fatalf("%s: %v", body, problem)
		}
		if want := (contract.Principal{Kind: contract.PrincipalSession, Session: "session-a"}); f.who != want || f.room != "room-a" {
			t.Errorf("%s: ran as %+v in %q, want %+v in room-a", body, f.who, f.room, want)
		}
	}
	_, problem := toolAPI(&toolService{}).sessionForward(toolConversation)(context.Background(), contract.MethodSessionList, []byte(`{"room":"horizon"}`))
	if problem == nil || problem.Code != contract.ErrForbidden || !strings.Contains(problem.Message, "not your room") {
		t.Fatalf("another room: %v, want it refused as foreign", problem)
	}
}

// A tool call reaches the methods its agent sees, a box's among them, and none of the box's or a harness's own.
func TestAToolCallReachesOnlyWhatItsAgentSees(t *testing.T) {
	f := &toolService{}
	forward := toolAPI(f).sessionForward(toolConversation)
	if _, problem := forward(context.Background(), contract.MethodQuestionAsk, []byte(`{"text":"which?","meanwhile":"waiting"}`)); problem != nil || !f.ask {
		t.Fatalf("question.ask: %v, reached %v", problem, f.ask)
	}
	for _, m := range []contract.Method{contract.MethodBoxHello, contract.MethodAgentDispatch, contract.MethodAgentControl, contract.MethodComputeAnswer, contract.MethodHostexecRun, contract.MethodHandoffResult, contract.MethodRoomCreate, "no.such"} {
		if _, problem := forward(context.Background(), m, []byte(`{}`)); problem == nil || problem.Code != contract.ErrForbidden {
			t.Errorf("%s: %v, want it refused", m, problem)
		}
	}
}

// A tool call submits only the operations its agent's actions name, with the room and grant its box socket would give them.
func TestAToolCallSubmitsOnlyItsAgentsOperations(t *testing.T) {
	f := &toolService{}
	forward := toolAPI(f).sessionForward(toolConversation)
	if _, problem := forward(context.Background(), contract.MethodOpSubmit, []byte(`{"operation":{"kind":"hostexec.grant","args":{"hosts":["lab"],"reason":"tests"}}}`)); problem != nil {
		t.Fatal(problem)
	}
	grant, _ := f.op.Args.(contract.HostexecGrantArgs)
	if self := (contract.Principal{Kind: contract.PrincipalSession, Session: "session-a"}); f.op.Room != "room-a" || grant.Room != "room-a" || grant.To != self {
		t.Fatalf("operation in %q, grant %+v", f.op.Room, grant)
	}
	// Its box socket may submit an operation no agent action names; its tool call may not.
	global := `{"operation":{"kind":"addon.global","args":{"addon":"skill","name":"x"}}}`
	f.op = nil
	if _, problem := forward(context.Background(), contract.MethodOpSubmit, []byte(global)); problem == nil || problem.Code != contract.ErrForbidden || f.op != nil {
		t.Errorf("tool call: %v, submitted %v", problem, f.op != nil)
	}
	if w := request(toolAPI(f).handler(boxCaller()), "/v1/op.submit", global); w.Code != http.StatusOK || f.op == nil {
		t.Errorf("box socket: HTTP %d, submitted %v", w.Code, f.op != nil)
	}
}

// An in-box agent's conversation runs no Dyna tool in the engine.
func TestAnAgentsConversationRunsNoToolCall(t *testing.T) {
	c := toolConversation
	c.Agent = "agent-1"
	f := &toolService{}
	if _, problem := toolAPI(f).sessionForward(c)(context.Background(), contract.MethodSessionList, []byte(`{}`)); problem == nil || problem.Code != contract.ErrForbidden || f.who != (contract.Principal{}) {
		t.Fatalf("%v, ran as %+v", problem, f.who)
	}
}

// A tool call's body is held to its method's limit, as on the box socket.
func TestAToolCallsBodyLimit(t *testing.T) {
	body := `{"text":"` + strings.Repeat("x", 4<<20) + `","meanwhile":"m"}`
	f := &toolService{}
	_, problem := toolAPI(f).sessionForward(toolConversation)(context.Background(), contract.MethodQuestionAsk, []byte(body))
	if problem == nil || problem.Code != contract.ErrTooLarge || f.ask {
		t.Fatalf("%v, reached %v", problem, f.ask)
	}
}
