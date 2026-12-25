package engine

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/prompt"
)

func TestSoulIsInThePromptAndChangesWhileRunning(t *testing.T) {
	r := setupCouncil(t)
	render := func() string {
		session, err := r.s.store.Session(r.ctx, r.worker)
		if err != nil {
			t.Fatal(err)
		}
		vars, problem := r.s.currentPrompt(r.ctx, session, contract.BoxSize{})
		if problem != nil {
			t.Fatal(problem)
		}
		return prompt.Session(vars)
	}
	before := render()
	if !strings.Contains(before, prompt.DefaultSoul) {
		t.Fatal("an agent without a SOUL.md has no default")
	}
	const soul = "You look after the docs."
	if _, e := r.s.SessionSoul(r.ctx, as(r.a), contract.SessionSoulRequest{Session: r.worker, Soul: soul}); e != nil {
		t.Fatal(e)
	}
	// The next turn gets the changed prompt, which the harnesses send as an update. Everything around the text stays.
	if after := render(); after != strings.Replace(before, prompt.DefaultSoul, soul, 1) {
		t.Fatalf("changed more than SOUL.md:\n%s", after)
	}
	var wakes int
	if err := r.s.store.Read().QueryRowContext(r.ctx, "SELECT COUNT(*) FROM deliveries WHERE to_id=? AND state='pending'", r.worker).Scan(&wakes); err != nil || wakes != 0 {
		t.Fatalf("%d deliveries: %v", wakes, err)
	}
	if _, e := r.s.SessionSoul(r.ctx, ari, contract.SessionSoulRequest{Session: r.worker}); e != nil || render() != before {
		t.Fatalf("an empty text did not bring the default back: %v", e)
	}
}

func TestWhoMayChangeASoul(t *testing.T) {
	r := setupCouncil(t)
	started, e := r.s.SessionStart(r.ctx, as(r.worker), contract.SessionStartRequest{Room: r.room, Profile: "test", Soul: "You test."})
	if e != nil || r.session(started.Session).Soul != "You test." {
		t.Fatalf("start with a SOUL.md: %v", e)
	}
	helper := started.Session
	worker := r.session(r.worker).Name
	for _, tc := range []struct {
		name   string
		by     contract.Principal
		target contract.SessionID
		refuse string // what the refusal says to do
	}{
		{"the user", ari, r.b, ""},
		{"a parent", as(r.worker), helper, ""},
		{"a member for the crew", as(r.b), helper, ""},
		{"a member for another member", as(r.a), r.b, ""},
		{"an agent for itself", as(helper), helper, "Ask the user or " + worker + " to change it."},
		{"a member for itself", as(r.a), r.a, "Ask the user or "},
		{"an agent for its parent", as(helper), r.worker, "Ask the user or "},
	} {
		_, e := r.s.SessionSoul(r.ctx, tc.by, contract.SessionSoulRequest{Session: tc.target, Soul: "New."})
		if tc.refuse == "" && e != nil || tc.refuse != "" && (e == nil || e.Code != contract.ErrForbidden || !strings.Contains(e.Message, tc.refuse)) {
			t.Errorf("%s: %v", tc.name, e)
		}
	}
	long := strings.Repeat("word ", contract.SoulWords+1)
	if _, e := r.s.SessionSoul(r.ctx, ari, contract.SessionSoulRequest{Session: helper, Soul: long}); e == nil || !strings.Contains(e.Message, "200 words") {
		t.Fatalf("too long: %v", e)
	}
	if _, e := r.s.SessionStart(r.ctx, as(r.worker), contract.SessionStartRequest{Room: r.room, Profile: "test", Soul: long}); e == nil {
		t.Fatal("started with one that is too long")
	}
}

func TestALoneRootAsksTheUserForItsSoul(t *testing.T) {
	s, _, root, ctx := setupRoot(t)
	if _, e := s.SessionSoul(ctx, as(root), contract.SessionSoulRequest{Session: root, Soul: "Me."}); e == nil || !strings.HasSuffix(e.Message, "Ask the user to change it.") {
		t.Fatalf("%v", e)
	}
}
