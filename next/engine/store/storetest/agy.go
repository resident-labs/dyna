package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/engine/store"
)

// BeginAgyCutover begins the Antigravity cutover as the engine does once every registered host is known not to be the
// engine's own and a read-only inspection found each clean. The store needs at least one host, every one ready.
func BeginAgyCutover(t testing.TB, st *store.Store) store.AgyCutover {
	t.Helper()
	hosts, err := st.HostRegistrations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts.Open() {
		if err := st.SetEngineHost(context.Background(), h.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := st.PlanAgyCutover(context.Background(), func(_ context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		var out []store.AgyHostEvidence
		for _, r := range snapshot.Open() {
			out = append(out, store.AgyHostEvidence{Registration: r.ID, Host: r.Host, Verified: true})
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cutover, err := st.BeginAgyCutover(context.Background(), plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return cutover
}
