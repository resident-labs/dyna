package store

import (
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// The end of a switch wakes the open sessions that wait with work, and only those.
func TestSwitchEndWakesWaitingSessions(t *testing.T) {
	r := newLimitRig(t)
	r.post("a")
	r.kicked = nil
	_, attempt, err := r.s.BeginProviderSwitch(r.ctx, LegacyRoutes{}, contract.ProviderAnthropic, "x", r.now)
	if err != nil {
		t.Fatal(err)
	}
	r.s.CloseProviderRoute(r.ctx, attempt, r.now)
	r.s.ProviderRuntimeStarting(r.ctx, attempt, r.now)
	if err := r.s.PublishProviderActivation(r.ctx, attempt, r.now); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.kicked, []contract.SessionID{"a"}) {
		t.Fatalf("woke %v, want only the session with waiting work", r.kicked)
	}
}
