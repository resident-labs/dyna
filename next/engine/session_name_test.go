package engine

import (
	"encoding/json"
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

func TestDynaNamesASession(t *testing.T) {
	s, id, root, ctx := setupRoot(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	names := map[string]bool{}
	for range 3 {
		// A box that runs an older CLI still sends a name, which Dyna ignores.
		var req contract.SessionStartRequest
		dec := json.NewDecoder(strings.NewReader(`{"room":"` + string(id) + `","name":"fix-ci-2","profile":"test"}`))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			t.Fatal(err)
		}
		started, e := s.SessionStart(ctx, caller, req)
		if e != nil {
			t.Fatal(e)
		}
		if !slices.Contains(room.FirstNames, started.Name) || names[started.Name] {
			t.Fatalf("name %q after %v", started.Name, names)
		}
		names[started.Name] = true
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

func TestFirstMemberHasANameAndKeepsTheAliases(t *testing.T) {
	s, id, first, ctx := setupRoot(t)
	member, err := s.store.Session(ctx, first)
	if err != nil || !slices.Contains(room.FirstNames, member.Name) {
		t.Fatalf("first member: %q %v", member.Name, err)
	}
	if _, e := s.SessionRename(ctx, ari, contract.SessionRenameRequest{Session: first, Name: "review-lead"}); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"root", "council", member.Name, "review-lead"} {
		if got, err := s.store.SessionByName(ctx, id, name); err != nil || got.ID != first {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
}
