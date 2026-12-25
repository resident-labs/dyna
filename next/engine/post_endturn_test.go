package engine

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// An agent on an older CLI still sends the flag, with or without a turn, here and to another room.
func TestAPostIgnoresEndTurn(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	other, problem := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "other", RootProfile: "test"})
	if problem != nil {
		t.Fatal(problem)
	}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	for _, req := range []contract.PostRequest{{Room: room, Text: "here", EndTurn: true}, {Room: other.Room, Text: "there", Mentions: []string{"root"}, EndTurn: true}} {
		if _, problem := s.Post(ctx, caller, req); problem != nil {
			t.Fatalf("%s: %+v", req.Text, problem)
		}
		events, err := s.store.Events(ctx, req.Room, 0, 10, []contract.EventType{"post.created"})
		if err != nil || len(events) != 1 || events[0].Body.(contract.PostCreated).Text != req.Text {
			t.Fatalf("%s: %+v %v", req.Text, events, err)
		}
	}
}

func TestACPTaskGoalDoneSettlesViaEngineStop(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	by := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	made, e := s.TaskStart(ctx, by, taskRequest())
	if e != nil {
		t.Fatal(e)
	}
	lead := contract.Principal{Kind: contract.PrincipalSession, Session: made.Task.Lead}
	sqlExec(t, s.store, `UPDATE boxes SET state='ready' WHERE session=?`, lead.Session)
	turnEvent, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	turn := contract.TurnID("turn_acp_task")
	if d, err := s.store.DispatchConversation(ctx, lead.Session, turn, turnEvent, false, false, store.ConversationPlan{}); err != nil || d.Turn != turn {
		t.Fatalf("dispatch %+v: %v", d, err)
	}
	sqlExec(t, s.store, `UPDATE turns SET harness='agy' WHERE id=?`, turn)

	// Calling GoalDone (the same API path as `dyna goal done`) records CompletedTurn and requests engine turn stop.
	done, problem := s.GoalDone(ctx, lead, contract.GoalDoneRequest{Summary: "verified on acp"})
	if problem != nil || done.CompletedTurn != turn {
		t.Fatalf("GoalDone: resp=%+v problem=%+v", done, problem)
	}
	if stopped, err := s.store.StopRequested(ctx, lead.Session); err != nil || stopped != turn {
		t.Fatalf("expected engine stop request for %s, got %q (%v)", turn, stopped, err)
	}
	// When the ACP harness stops cleanly in response to the engine stop, TurnOutput settles the task as completed.
	if _, problem := s.TurnOutput(ctx, lead, contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnStopped}); problem != nil {
		t.Fatalf("TurnOutput after stop: %+v", problem)
	}
	listed, problem := s.TaskList(ctx, by, contract.TaskListRequest{Room: room, All: true})
	if problem != nil || len(listed.Tasks) != 1 || listed.Tasks[0].State != contract.TaskDone {
		t.Fatalf("expected task done, got %+v (%v)", listed, problem)
	}
}
