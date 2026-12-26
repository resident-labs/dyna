package room

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestTheMemberAtTheTopAnswersForAJob(t *testing.T) {
	for _, tc := range []struct {
		name  string
		down  map[contract.SessionID]bool
		wants contract.SessionID
	}{
		{"it can receive", nil, "otis"},
		{"it is down", map[contract.SessionID]bool{"otis": true}, "ada"},
		{"all are down", map[contract.SessionID]bool{"otis": true, "ada": true}, ""},
	} {
		// The picker ranks members that can receive first.
		tree := NewTree([]Node{{ID: "ada", Down: tc.down["ada"]}, {ID: "otis", Down: tc.down["otis"]}, {ID: "lead", Parent: "otis"}, {ID: "helper", Parent: "lead"}})
		if got := tree.Answers("helper"); got != tc.wants {
			t.Errorf("%s: %q answers, want %q", tc.name, got, tc.wants)
		}
	}
}
