package engine

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// A root's child starts small; set_size shrinks a box for the owner or an ancestor, refuses growth with the next step, and a
// lifecycle write decided on an older read cannot put the old size back.
func TestSessionSetSizeShrinksOnly(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	lead, problem := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Name: "lead", Profile: "test", Goal: "Do the work"})
	if problem != nil {
		t.Fatal(problem)
	}
	stale, err := s.store.Box(ctx, lead.Box)
	if err != nil || stale.Size.Name != contract.BoxSizeSmall {
		t.Fatalf("root's child size %q: %v", stale.Size.Name, err)
	}
	if _, p := s.SessionSetSize(ctx, owner, contract.SessionSetSizeRequest{Session: lead.Session, Size: contract.BoxSizeMedium}); p == nil || p.Code != contract.ErrInvalid || !strings.Contains(p.Message, "Start a new session with size medium") {
		t.Fatalf("grow: %v", p)
	}
	if _, p := s.SessionSetSize(ctx, owner, contract.SessionSetSizeRequest{Session: lead.Session, Size: "tiny"}); p == nil || p.Code != contract.ErrInvalid {
		t.Fatalf("unknown size: %v", p)
	}
	if _, p := s.SessionSetSize(ctx, owner, contract.SessionSetSizeRequest{Session: lead.Session, Size: contract.BoxSizeSmall}); p == nil || p.Code != contract.ErrInvalid {
		t.Fatalf("same size: %v", p)
	}
	helper, problem := s.SessionStart(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: lead.Session}, contract.SessionStartRequest{Room: room, Name: "helper", Profile: "test", Size: contract.BoxSizeSmall, Goal: "Do the work"})
	if problem != nil {
		t.Fatal(problem)
	}
	if _, p := s.SessionSetSize(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: helper.Session}, contract.SessionSetSizeRequest{Session: lead.Session, Size: contract.BoxSizeAgent}); p == nil || p.Code != contract.ErrForbidden {
		t.Fatalf("child shrinking its parent: %v", p)
	}
	if _, p := s.SessionSetSize(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: root}, contract.SessionSetSizeRequest{Session: helper.Session, Size: contract.BoxSizeAgent}); p != nil {
		t.Fatalf("root shrinking a grandchild: %v", p)
	}
	if _, p := s.SessionSetSize(ctx, owner, contract.SessionSetSizeRequest{Session: lead.Session, Size: contract.BoxSizeAgent}); p != nil {
		t.Fatal(p)
	}
	event, err := s.engineEvent(room, contract.BoxChanged{Box: stale.ID, Session: stale.Session})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.TransitionBox(ctx, stale, contract.BoxStopped, "", event); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[contract.BoxID]contract.BoxSizeName{lead.Box: contract.BoxSizeAgent, helper.Box: contract.BoxSizeAgent} {
		if b, err := s.store.Box(ctx, id); err != nil || b.Size.Name != want {
			t.Fatalf("box %s size %q, want %s: %v", id, b.Size.Name, want, err)
		}
	}
	var told int
	if err := s.store.Read().QueryRowContext(ctx, "SELECT count(*) FROM events WHERE type='session.size_changed' AND json_extract(CAST(body AS TEXT),'$.session')=?", lead.Session).Scan(&told); err != nil || told != 1 {
		t.Fatalf("size events %d: %v", told, err)
	}
}
