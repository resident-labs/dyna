package engine

import (
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestControlsEnforceAuthority(t *testing.T) {
	s, room, worker, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	if _, problem := s.RoomPause(ctx, caller, contract.RoomPauseRequest{Room: room, Paused: true}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("worker paused room: %v", problem)
	}
	var root contract.SessionID
	if err := s.store.Read().QueryRowContext(ctx, "SELECT parent FROM sessions WHERE id=?", worker).Scan(&root); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.SessionStop(ctx, caller, contract.SessionStopRequest{Session: root}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("worker stopped ancestor: %v", problem)
	}
}

// fl-rea, 2026-12-10: a paused room's box sat pending, which kept CI runners off its host. It waits stopped instead, holding
// nothing, and starts again like any stopped box once the room is unpaused.
func TestAPausedRoomsBoxWaitsStopped(t *testing.T) {
	s, room, worker, ctx := setup(t)
	if _, problem := s.RoomPause(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.RoomPauseRequest{Room: room, Paused: true}); problem != nil {
		t.Fatal(problem)
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET state='pending',reason='memory',want='run' WHERE session=?", worker)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.reconciler.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	var state, reason string
	if err := s.store.Read().QueryRowContext(ctx, "SELECT state,reason FROM boxes WHERE session=?", worker).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != string(contract.BoxStopped) || reason != "its room is paused" {
		t.Fatalf("box %s (%s), want stopped", state, reason)
	}
}
