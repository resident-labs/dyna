package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

func TestStartingASecondOpenSessionWithANameSaysSo(t *testing.T) {
	s, room, root, ctx := setup(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	first, e := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Parent: root, Name: "review", Profile: "test", Goal: "Do the work"})
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Parent: root, Name: "review", Profile: "test", Goal: "Do the work"})
	if e == nil || e.Code != contract.ErrConflict || !strings.Contains(e.Message, "session review ("+string(first.Session)+") is already open in this room") {
		t.Fatalf("%+v", e)
	}
}

func TestDynaNamesAnAgentAndItsJobLineIsOnlyALabel(t *testing.T) {
	s, id, root, ctx := setupRoot(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	if _, e := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: id, Profile: "test", Goal: " "}); e == nil || !strings.Contains(e.Message, "goal is required") {
		t.Fatalf("a start without a job line: %+v", e)
	}
	goals := func() (n int) {
		if err := s.store.Read().QueryRowContext(ctx, "SELECT count(*) FROM goals").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := goals()
	names := map[string]bool{}
	for range 3 {
		started, e := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: id, Profile: "test", Goal: "Fix the web build"})
		if e != nil {
			t.Fatal(e)
		}
		if !slices.Contains(room.FirstNames, started.Name) || names[started.Name] {
			t.Fatalf("name %q after %v", started.Name, names)
		}
		names[started.Name] = true
	}
	list, e := s.SessionList(ctx, caller, contract.SessionListRequest{Room: id})
	if e != nil {
		t.Fatal(e)
	}
	for _, session := range list.Sessions {
		if names[session.Name] && session.Goal != "Fix the web build" {
			t.Fatalf("%+v", session)
		}
	}
	if n := goals() - before; n != 0 {
		t.Fatalf("a job line made %d goals", n)
	}
	if _, e := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: id, Profile: "test", Goal: "Ship it", DoneWhen: "It is merged"}); e != nil {
		t.Fatal(e)
	}
	if n := goals() - before; n != 1 {
		t.Fatalf("doneWhen made %d goals", n)
	}
}

func TestARenamedSessionStillAnswersToItsOldName(t *testing.T) {
	s, id, root, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	started, e := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: id, Name: "fix-ci-2", Profile: "test", Goal: "Fix CI"})
	if e != nil {
		t.Fatal(e)
	}
	renamed, e := s.SessionRename(ctx, caller, contract.SessionRenameRequest{Session: "fix-ci-2"})
	if e != nil || !slices.Contains(room.FirstNames, renamed.Name) {
		t.Fatalf("%+v %+v", renamed, e)
	}
	if kept, e := s.SessionRename(ctx, caller, contract.SessionRenameRequest{Session: started.Session, Goal: "Fix the web build"}); e != nil || kept.Name != renamed.Name {
		t.Fatalf("a new job line changed the name: %+v %+v", kept, e)
	}
	for _, name := range []string{"fix-ci-2", renamed.Name, strings.ToLower(renamed.Name)} {
		post, e := s.Post(ctx, caller, contract.PostRequest{Room: id, Text: "hi", Mentions: []string{name}})
		if e != nil {
			t.Fatalf("%s: %+v", name, e)
		}
		var to contract.SessionID
		if err := s.store.Read().QueryRowContext(ctx, "SELECT to_id FROM deliveries WHERE seq=?", post.Seq).Scan(&to); err != nil || to != started.Session {
			t.Fatalf("%s reached %q, %v", name, to, err)
		}
	}
	// The name the session has now wins over one another session had.
	other, e := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: id, Name: "fix-ci-2", Profile: "test", Goal: "Fix CI again"})
	if e != nil {
		t.Fatal(e)
	}
	if got, err := s.store.SessionByName(ctx, id, "fix-ci-2"); err != nil || got.ID != other.Session {
		t.Fatalf("%+v %v", got, err)
	}
	if _, e := s.SessionRename(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: other.Session}, contract.SessionRenameRequest{Session: started.Session, Name: "Maeve"}); e == nil || e.Code != contract.ErrForbidden {
		t.Fatalf("a sibling renamed it: %+v", e)
	}
	if _, e := s.SessionRename(ctx, caller, contract.SessionRenameRequest{Session: started.Session, Name: "FIX-CI-2"}); e == nil || e.Code != contract.ErrConflict {
		t.Fatalf("took an open session's name: %+v", e)
	}
	// An unset shell variable reaches nobody.
	if _, e := s.SessionClose(ctx, caller, contract.SessionCloseRequest{Session: ""}); e == nil || e.Code != contract.ErrNotFound {
		t.Fatalf("closed a session with no name: %+v", e)
	}
}

func TestRootKeepsItsNameAndTakesAJobLine(t *testing.T) {
	s, id, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	for _, name := range []string{"Maeve", ""} {
		if _, e := s.SessionRename(ctx, owner, contract.SessionRenameRequest{Session: root, Name: name}); e == nil || e.Code != contract.ErrInvalid {
			t.Fatalf("renamed root to %q: %+v", name, e)
		}
	}
	if _, e := s.SessionRename(ctx, owner, contract.SessionRenameRequest{Session: root, Goal: "Run the room"}); e != nil {
		t.Fatal(e)
	}
	if got, err := s.store.SessionByName(ctx, id, "root"); err != nil || got.ID != root {
		t.Fatalf("%+v %v", got, err)
	}
}
