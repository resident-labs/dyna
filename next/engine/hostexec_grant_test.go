package engine

import (
	"database/sql"
	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"strings"
	"testing"
	"time"
)

func TestRootDefaultGrant(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	g, err := s.store.ListActiveGrants(ctx, room, contract.Principal{Kind: contract.PrincipalSession, Session: root}, s.now())
	if err != nil || len(g) != 1 || g[0].Hosts[0] != contract.AllHosts || !g[0].Expires.IsZero() {
		t.Fatalf("root grant %+v: %v", g, err)
	}
}
func TestGrantOperation(t *testing.T) {
	s, room, worker, ctx := setup(t)
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.grant": s.HostexecGrant()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	target := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	a := contract.HostexecGrantArgs{Room: room, To: target, Hosts: []contract.HostName{"host"}, Reason: "Inspect logs"}
	res, problem := s.OpSubmit(ctx, owner, contract.OpSubmitRequest{Operation: contract.Operation{Room: room, Kind: "hostexec.grant", Args: a}})
	if problem != nil || res.Operation.Class != contract.ClassOwner || res.Operation.State != contract.OpDone {
		t.Fatalf("result %+v %v", res, problem)
	}
	g, err := s.store.ListActiveGrants(ctx, room, target, s.now())
	if err != nil || len(g) != 1 || !g[0].Expires.IsZero() {
		t.Fatalf("grant %+v %v", g, err)
	}
}

func TestHostGrantAfterEngineMove(t *testing.T) {
	s, room, worker, ctx := setup(t)
	no := false
	if err := s.store.AddHost(ctx, box.Host{Name: "capacity", EngineHost: &no}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.grant": s.HostexecGrant()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	to := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	args := contract.HostexecGrantArgs{Room: room, To: to, Hosts: []contract.HostName{"capacity"}, Reason: "Inspect"}
	result, problem := s.OpSubmit(ctx, to, contract.OpSubmitRequest{Operation: contract.Operation{Room: room, Kind: "hostexec.grant", Args: args}})
	if problem != nil || result.Operation.State != contract.OpPending {
		t.Fatalf("submit: %+v %v", result, problem)
	}
	grants, err := s.store.ListActiveGrants(ctx, room, to, s.now())
	if err != nil || len(grants) != 0 {
		t.Fatalf("unapproved grant: %+v %v", grants, err)
	}
	// A restart no longer expires the request; it waits for a decision.
	if err := s.store.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := s.store.Operation(ctx, result.Operation.ID)
	if err != nil || old.Operation.State != contract.OpPending {
		t.Fatalf("old request: %+v %v", old, err)
	}
	card := s.HostexecGrant().Card(ctx, args, to)
	if !strings.Contains(card.Body, "may hold the model sign-ins. Approve only if you trust this session with them.") {
		t.Fatal(card.Body)
	}
}

func TestHostexecList(t *testing.T) {
	s, room, worker, ctx := setup(t)
	var root contract.SessionID
	if err := s.store.Read().QueryRowContext(ctx, "SELECT parent FROM sessions WHERE id=?", worker).Scan(&root); err != nil {
		t.Fatal(err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	target := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	now := s.now()
	for _, g := range []contract.Grant{
		{ID: "active", Kind: contract.GrantHostExec, Room: room, To: target, By: owner, Created: now.Add(time.Second), Hosts: []contract.HostName{"host"}},
		{ID: "closed", Kind: contract.GrantHostExec, Room: room, To: contract.Principal{Kind: contract.PrincipalSession, Session: worker}, By: owner, Created: now},
		{ID: "revoked", Kind: contract.GrantHostExec, Room: room, To: target, By: owner, Created: now},
	} {
		if err := s.store.CreateGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE grants SET revoked_at=? WHERE id='revoked'", now.UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.SessionClose(ctx, owner, contract.SessionCloseRequest{Session: worker}); problem != nil {
		t.Fatal(problem)
	}
	got, problem := s.HostexecList(ctx, owner, contract.HostexecListRequest{})
	if problem != nil || len(got.Grants) != 2 || got.Grants[0].ID != "active" || got.Grants[1].To != target || got.Grants[1].Hosts[0] != contract.AllHosts || !got.Grants[1].Expires.IsZero() {
		t.Fatalf("grants: %+v, %v", got, problem)
	}
}

// Host access names one of Dyna's hosts: a grant on any other name is refused with the ones there are, and a run on a host
// that is gone, under its old grant or a grant on every host, says so rather than failing inside.
func TestHostAccessNamesOnlyDynaHosts(t *testing.T) {
	s, room, worker, ctx := setup(t)
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.grant": s.HostexecGrant()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	who := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	args := contract.HostexecGrantArgs{Room: room, To: who, Hosts: []contract.HostName{"host", "netherite"}, Reason: "reach TJ's PC"}
	_, problem := s.OpSubmit(ctx, who, contract.OpSubmitRequest{Operation: contract.Operation{Room: room, Kind: "hostexec.grant", Args: args}})
	if problem == nil || problem.Code != contract.ErrInvalid || !strings.Contains(problem.Message, "host netherite is not a Dyna host. Dyna's hosts are host, control-plane (the engine's host).") {
		t.Fatalf("grant on an unknown host: %+v", problem)
	}
	for _, hosts := range [][]contract.HostName{{"gone"}, {contract.AllHosts}} {
		if err := s.store.CreateGrant(ctx, contract.Grant{ID: contract.GrantID("grant_" + string(hosts[0])), Kind: contract.GrantHostExec, Room: room, To: who, Hosts: hosts, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: s.now()}); err != nil {
			t.Fatal(err)
		}
		_, problem := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "gone", Command: "true"})
		if problem == nil || !strings.Contains(problem.Message, "host gone is not a Dyna host.") {
			t.Fatalf("run under %v on a host that is gone: %+v", hosts, problem)
		}
	}
}
