package engine

import (
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// An older CLI still sends a goal beside the brief. The agent reads it as part of the brief, and its parent sees one line.
func TestAGoalFromAnOlderCLIJoinsTheBrief(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	for _, c := range []struct{ goal, done, brief, text, line string }{
		{"Fix the clock", "it ticks", "Read clock.go.", "Goal: Fix the clock\n\nDone when: it ticks\n\nRead clock.go.", "Goal: Fix the clock"},
		{"", "", "# Review the clock\n\nRead clock.go.", "# Review the clock\n\nRead clock.go.", "Review the clock"},
	} {
		started, problem := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Parent: root, Profile: "test", Goal: c.goal, DoneWhen: c.done, Brief: c.brief})
		if problem != nil {
			t.Fatal(problem)
		}
		events := eventsOf[contract.SessionStarted](t, s, ctx, room)
		if last := events[len(events)-1]; last.Goal != "" || last.DoneWhen != "" || last.Brief != c.text || last.Text() != c.text {
			t.Fatalf("started with %+v", last)
		}
		children, err := s.store.ContextChildren(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(children, func(child store.ContextChild) bool { return child.Name == started.Name && child.Item == c.line }) {
			t.Fatalf("the parent sees %+v, want %s with %q", children, started.Name, c.line)
		}
	}
}
