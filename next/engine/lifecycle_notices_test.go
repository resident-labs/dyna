package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

func TestTurnEndedByCloseIsNotAFailedTurn(t *testing.T) {
	r := newTreeRig(t)
	turn := r.begin(r.child)
	if _, e := r.s.SessionClose(r.ctx, asSession(r.lead), contract.SessionCloseRequest{Session: r.child}); e != nil {
		t.Fatal(e)
	}
	// Close stops the agent program, and the runner reports that as a failed harness.
	r.end(r.child, turn, contract.TurnFailed, contract.CauseHarnessFailed, "")
	var outcome contract.TurnOutcome
	for _, ended := range eventBodies[contract.TurnEnded](r, "turn.ended", r.lead) {
		if ended.Session == r.child {
			t.Fatalf("the parent got the close's turn end: %+v", ended)
		}
	}
	if err := r.st.Read().QueryRowContext(r.ctx, "SELECT outcome FROM turns WHERE id=?", turn).Scan(&outcome); err != nil || outcome != contract.TurnStopped {
		t.Fatalf("outcome %q: %v", outcome, err)
	}
	r.pass()
	if got := r.failures(r.lead); len(got) != 0 {
		t.Fatalf("failure notices %+v", got)
	}
}

func TestSessionListPagesForASession(t *testing.T) {
	r := newTreeRig(t)
	for i := range 30 {
		if _, e := r.s.SessionStart(r.ctx, ownerCaller, contract.SessionStartRequest{Room: r.room, Name: fmt.Sprintf("w%02d", i), Profile: "test"}); e != nil {
			t.Fatal(e)
		}
	}
	root := asSession(r.root)
	page, e := r.s.SessionList(r.ctx, root, contract.SessionListRequest{Room: r.room})
	if e != nil || len(page.Sessions) != contract.SessionListPage || page.Next != page.Sessions[len(page.Sessions)-1].ID {
		t.Fatalf("first page %d next %q: %v", len(page.Sessions), page.Next, e)
	}
	rest, e := r.s.SessionList(r.ctx, root, contract.SessionListRequest{Room: r.room, After: page.Next})
	if e != nil || rest.Next != "" || len(page.Sessions)+len(rest.Sessions) != 33 {
		t.Fatalf("rest %d next %q: %v", len(rest.Sessions), rest.Next, e)
	}
	all, e := r.s.SessionList(r.ctx, ownerCaller, contract.SessionListRequest{Room: r.room})
	if e != nil || len(all.Sessions) != 33 || all.Next != "" {
		t.Fatalf("owner list %d: %v", len(all.Sessions), e)
	}
	children, e := r.s.SessionList(r.ctx, root, contract.SessionListRequest{Room: r.room, Parent: r.lead})
	if e != nil || len(children.Sessions) != 1 || children.Sessions[0].ID != r.child {
		t.Fatalf("children %+v: %v", children.Sessions, e)
	}
}

func TestActivityKindReachesTheSessionList(t *testing.T) {
	r := newTreeRig(t)
	r.turn(r.child, "working on it")
	r.turn(r.lead, "good")
	r.notice(r.child)
	turn := r.begin(r.child)
	childSummary := func() contract.SessionSummary {
		page, e := r.s.SessionList(r.ctx, ownerCaller, contract.SessionListRequest{Room: r.room})
		if e != nil {
			t.Fatal(e)
		}
		for _, session := range page.Sessions {
			if session.ID == r.child {
				return session
			}
		}
		t.Fatal("no child")
		return contract.SessionSummary{}
	}
	if got := childSummary(); !got.ActivityAt.IsZero() {
		t.Fatalf("activityAt before activity = %v, want zero", got.ActivityAt)
	}
	var prev time.Time
	for _, tc := range []struct{ kind, want contract.ActivityKind }{
		{contract.ActivityCompaction, contract.ActivityCompaction},
		{contract.ActivityModel, contract.ActivityModel},
		{contract.ActivityModelWait, contract.ActivityModelWait},
		{"", contract.ActivityTool}, // a box agent that predates kinds
	} {
		r.advance(time.Minute)
		wantAt := r.now().UTC()
		if _, e := r.s.TurnActivity(r.ctx, asSession(r.child), contract.TurnActivityRequest{Turn: turn, Kind: tc.kind, Label: "x"}); e != nil {
			t.Fatal(e)
		}
		got := childSummary()
		if got.ActivityKind != tc.want {
			t.Fatalf("kind %q listed as %q, want %q", tc.kind, got.ActivityKind, tc.want)
		}
		if !got.ActivityAt.Equal(wantAt) || !got.ActivityAt.After(prev) {
			t.Fatalf("activityAt = %v (prev %v), want %v", got.ActivityAt, prev, wantAt)
		}
		prev = got.ActivityAt
	}
	r.advance(time.Minute)
	if _, e := r.s.TurnActivity(r.ctx, asSession(r.child), contract.TurnActivityRequest{Turn: turn, Kind: contract.ActivityTool, Label: "x", Finished: &contract.ToolFinished{Call: "c"}}); e != nil {
		t.Fatal(e)
	}
	if got := childSummary(); !got.ActivityAt.Equal(prev) {
		t.Fatalf("finished call moved activityAt to %v, want %v", got.ActivityAt, prev)
	}
	if _, e := r.s.TurnActivity(r.ctx, asSession(r.child), contract.TurnActivityRequest{Turn: turn, Kind: "dancing", Label: "x"}); e == nil || e.Code != contract.ErrInvalid {
		t.Fatalf("unknown kind: %+v", e)
	}
}
