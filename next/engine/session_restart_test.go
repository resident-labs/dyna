package engine

import (
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestSessionRestartOwnerAndState(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	req := contract.SessionRestartRequest{Session: root}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	if _, problem := s.SessionRestart(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: root}, req); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("session caller: %v", problem)
	}
	if _, problem := s.SessionRestart(ctx, owner, req); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("nonfailed box: %v", problem)
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE boxes SET state='failed',reason='failure' WHERE session=?`, root)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.SessionRestart(ctx, owner, req); problem != nil {
		t.Fatalf("failed root: %v", problem)
	}
	if _, problem := s.SessionRestart(ctx, owner, req); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("repeated restart: %v", problem)
	}
	events, err := s.store.Events(ctx, room, 0, 100, []contract.EventType{"box.changed"})
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	body := last.Body.(contract.BoxChanged)
	if last.From.Kind != contract.PrincipalOwner || body.Session != root || body.From != contract.BoxFailed || body.To != contract.BoxPending {
		t.Fatalf("restart event: %+v", last)
	}
}

func TestSessionReplaceBoxRequiresRoomRootAndExactBox(t *testing.T) {
	s, _, worker, ctx := setup(t)
	session, err := s.store.Session(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	var root contract.SessionID
	if err := s.store.Read().QueryRowContext(ctx, "SELECT parent FROM sessions WHERE id=?", worker).Scan(&root); err != nil {
		t.Fatal(err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	req := contract.SessionReplaceBoxRequest{Session: worker, Box: session.Box, Host: "other"}
	refuse := func(c contract.Principal, r contract.SessionReplaceBoxRequest, code contract.ErrorCode) {
		t.Helper()
		if result, p := s.SessionReplaceBox(ctx, c, r); p == nil || p.Code != code || result.Box != "" {
			t.Fatalf("caller %+v request %+v: %+v %+v, want %s", c, r, result, p, code)
		}
	}
	refuse(boxCaller(worker), req, contract.ErrForbidden)
	refuse(boxCaller(root), contract.SessionReplaceBoxRequest{Session: root, Box: session.Box, Host: "other"}, contract.ErrForbidden)
	refuse(owner, contract.SessionReplaceBoxRequest{Session: worker, Host: "other"}, contract.ErrInvalid)
	refuse(owner, contract.SessionReplaceBoxRequest{Session: worker, Box: session.Box}, contract.ErrInvalid)
	refuse(owner, req, contract.ErrConflict) // healthy box
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE boxes SET state='failed',host='host' WHERE session=?`, worker)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refuse(owner, contract.SessionReplaceBoxRequest{Session: worker, Box: "previous", Host: "other"}, contract.ErrConflict)
	refuse(boxCaller(root), contract.SessionReplaceBoxRequest{Session: "worker", Box: session.Box, Host: "host"}, contract.ErrInvalid)
	refuse(boxCaller(root), req, contract.ErrInvalid) // unknown target host
	current, err := s.store.Box(ctx, session.Box)
	if err != nil || current.State != contract.BoxFailed || current.Host != "host" {
		t.Fatalf("original %+v: %v", current, err)
	}
}
