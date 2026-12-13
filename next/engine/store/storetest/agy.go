package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/engine/store"
)

// BeginAgyCutover begins the Antigravity cutover as the engine does once a read-only inspection found every registered
// host clean. The store needs at least one host, every one ready.
func BeginAgyCutover(t testing.TB, st *store.Store) store.AgyCutover {
	t.Helper()
	cutover, err := st.BeginAgyCutover(context.Background(), func(_ context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		var out []store.AgyHostEvidence
		for _, r := range snapshot.Open() {
			out = append(out, store.AgyHostEvidence{Registration: r.ID, Host: r.Host, Verified: true})
		}
		return out, nil
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return cutover
}
