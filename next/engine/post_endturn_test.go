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

	// Session with no active turn succeeds, but EndedTurn stays empty.
	idleResp, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "no active turn", EndTurn: true})
	if problem != nil || idleResp.Event == "" || idleResp.EndedTurn != "" {
		t.Fatalf("idle endTurn: resp=%+v problem=%+v", idleResp, problem)
	}

	// Start a real active turn for root.
	sqlExec(t, s.store, `UPDATE boxes SET state='ready' WHERE session=?`, root)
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

	// Active-turn endTurn post receives engine-verified EndedTurn matching the active turn.
	activeResp, problem := s.Post(ctx, caller, contract.PostRequest{Room: room, Text: "final answer", ClientID: "cid_end_1", EndTurn: true})
	if problem != nil || activeResp.Event == "" || activeResp.EndedTurn != turn {
		t.Fatalf("active endTurn: resp=%+v problem=%+v", activeResp, problem)
	}

	// ClientID replay during the active turn preserves EndedTurn.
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
