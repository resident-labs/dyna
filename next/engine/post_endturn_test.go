package engine

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestPostEndTurnVerifiedByEngine(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	other, problem := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "other", RootProfile: "test"})
	if problem != nil {
		t.Fatal(problem)
	}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}

	// Owner cannot set endTurn.
	if _, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "owner", EndTurn: true}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("owner endTurn: %+v", problem)
	}

	// Cross-room session post cannot set endTurn.
	if _, problem := s.Post(ctx, caller, contract.PostRequest{Room: other.Room, Text: "cross", Mentions: []string{"root"}, EndTurn: true}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("cross-room endTurn: %+v", problem)
	}

	// Session with no active turn refuses endTurn before posting.
	if _, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "no active turn", EndTurn: true}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("idle endTurn should be refused: %+v", problem)
	}
	if events, err := s.store.Events(ctx, room, 0, 10, []contract.EventType{"post.created"}); err != nil || len(events) != 0 {
		t.Fatalf("refused idle endTurn should not create a post: %v %v", events, err)
	}

	// Start a real active PiG turn for root.
	sqlExec(t, s.store, `UPDATE boxes SET state='ready', harness='pig' WHERE session=?`, root)
	if _, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "do work", Mentions: []string{"root"}}); problem != nil {
		t.Fatal(problem)
	}
	turnEvent, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	turn := contract.TurnID("turn_active_1")
	if d, err := s.store.DispatchConversation(ctx, root, turn, turnEvent, false, false, store.ConversationPlan{}); err != nil || d.Turn != turn {
		t.Fatalf("dispatch %+v: %v", d, err)
	}

	// Active PiG turn endTurn post receives engine-verified EndedTurn matching the active turn.
	activeResp, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "final answer", ClientID: "cid_end_1", EndTurn: true})
	if problem != nil || activeResp.Event == "" || activeResp.EndedTurn != turn {
		t.Fatalf("active endTurn: resp=%+v problem=%+v", activeResp, problem)
	}

	// ClientID replay during the active PiG turn preserves EndedTurn.
	replayResp, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "final answer", ClientID: "cid_end_1", EndTurn: true})
	if problem != nil || replayResp.Event != activeResp.Event || replayResp.EndedTurn != turn {
		t.Fatalf("replay endTurn: resp=%+v problem=%+v", replayResp, problem)
	}

	// Normal post without endTurn does not set EndedTurn.
	normalResp, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "progress"})
	if problem != nil || normalResp.EndedTurn != "" {
		t.Fatalf("normal post: resp=%+v problem=%+v", normalResp, problem)
	}

	// Subscription HookPost rejects endTurn.
	if _, problem := s.HookPost(ctx, "sub_1", room, contract.PostRequest{Text: "hook", EndTurn: true}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("hook endTurn: %+v", problem)
	}
}

func TestPostEndTurnNotAcknowledgedOnACPHarness(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}

	sqlExec(t, s.store, `UPDATE boxes SET state='ready' WHERE session=?`, root)
	if _, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "do work", Mentions: []string{"root"}}); problem != nil {
		t.Fatal(problem)
	}
	turnEvent, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	turn := contract.TurnID("turn_acp_1")
	if d, err := s.store.DispatchConversation(ctx, root, turn, turnEvent, false, false, store.ConversationPlan{}); err != nil || d.Turn != turn {
		t.Fatalf("dispatch %+v: %v", d, err)
	}
	sqlExec(t, s.store, `UPDATE turns SET harness='agy' WHERE id=?`, turn)

	// Native ACP refuses endTurn before posting; ordinary posts still work.
	beforeEvents, err := s.store.Events(ctx, room, 0, 20, []contract.EventType{"post.created"})
	if err != nil {
		t.Fatal(err)
	}
	if _, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "rejected endTurn", EndTurn: true}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("ACP endTurn should be refused before posting: %+v", problem)
	}
	afterEvents, err := s.store.Events(ctx, room, 0, 20, []contract.EventType{"post.created"})
	if err != nil || len(afterEvents) != len(beforeEvents) {
		t.Fatalf("refused ACP endTurn created a post: before=%d after=%d err=%v", len(beforeEvents), len(afterEvents), err)
	}
	ordinary, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "ordinary reply"})
	if problem != nil || ordinary.Event == "" || ordinary.EndedTurn != "" {
		t.Fatalf("ordinary ACP post should succeed: resp=%+v problem=%+v", ordinary, problem)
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
