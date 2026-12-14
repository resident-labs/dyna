package engine

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

type retiringHost struct {
	fixtureRuntime
	result error
}

func (h *retiringHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return h.result
}

// A worker whose retirement fails keeps only its own claim. Its provider goes on serving every other conversation, and a
// worker whose runtime is gone is gone with it.
func TestFailedRetirementKeepsOnlyTheClaim(t *testing.T) {
	s, _, sid, _ := agySetup(t)
	ctx := t.Context()
	active := activateTestModel(t, s)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES(?,'','old',?,?,?)`, sid, active.Provider, active.Account, active.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	host := &retiringHost{}
	s.runtime.host = host
	check := func(result error, claims int) {
		t.Helper()
		host.result = result
		if err := s.retireWorkers(ctx, ""); claims == 1 && !errors.Is(err, result) || claims == 0 && err != nil {
			t.Fatalf("retire %v: %v", result, err)
		}
		snapshot, err := s.store.ProviderActivations(ctx)
		if err != nil || snapshot.Providers[active.Provider].State != contract.ProviderActive {
			t.Fatalf("retire %v changed the provider: %+v (%v)", result, snapshot.Providers[active.Provider], err)
		}
		if serves, err := s.store.ActivationServes(ctx, active); err != nil || !serves {
			t.Fatalf("retire %v stopped the activation serving other conversations: %v", result, err)
		}
		workers, err := s.store.RetiringWorkers(ctx, sid)
		if err != nil || len(workers) != claims {
			t.Fatalf("retire %v: %d claims, want %d (%v)", result, len(workers), claims, err)
		}
	}
	for _, failed := range []error{providerhost.ErrDisconnected, providerhost.ErrRetirementUnconfirmed, errors.New("podman exec failed")} {
		check(failed, 1)
	}
	check(providerhost.ErrRuntimeLost, 0)
}
