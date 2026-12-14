package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/resident-labs/dyna/engine/store"
)

// BeginAgyCutover begins the Antigravity cutover as the engine does once every registered host is known not to be the
// engine's own and an inspection accounted for each role. At least one ready compute host is required.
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
	plan, err := st.PlanAgyCutover(context.Background(), AgyEvidence)
	if err != nil {
		t.Fatal(err)
	}
	cutover, err := st.BeginAgyCutover(context.Background(), plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return cutover
}

// AgyEvidence scripts fresh identities for host-command roles and strict
// physical inventory only for compute registrations.
func AgyEvidence(_ context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
	var out []store.AgyHostEvidence
	for _, r := range snapshot.Open() {
		e := store.AgyHostEvidence{Registration: r.ID, Host: r.Host, Verified: !r.ExecOnly}
		if r.ExecOnly {
			e.BindExecOnly(fmt.Sprintf("%032x", r.ID))
		}
		out = append(out, e)
	}
	return out, nil
}
