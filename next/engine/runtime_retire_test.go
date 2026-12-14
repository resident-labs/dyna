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

func TestPredecessorLookupFailureKeepsOnlyTheWorkerBarrier(t *testing.T) {
	for _, verdict := range []error{nil, providerhost.ErrRuntimeLost, providerhost.ErrRetirementUnconfirmed} {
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
		check := func(result error, state contract.ProviderSwitchState, claims int) {
			t.Helper()
			host.result = result
			if err := s.retireWorkers(ctx, sid, ""); !errors.Is(err, result) {
				t.Fatalf("retire: got %v want %v", err, result)
			}
			snapshot, err := s.store.ProviderActivations(ctx)
			if err != nil || snapshot.Providers[active.Provider].State != state {
				t.Fatalf("retire %v: want %s, got %v (%v)", result, state, snapshot.Providers[active.Provider].State, err)
			}
			workers, err := s.store.RetiringWorkers(ctx, sid)
			if err != nil || len(workers) != claims {
				t.Fatalf("retire %v: %d claims, want %d (%v)", result, len(workers), claims, err)
			}
		}
		check(providerhost.ErrDisconnected, contract.ProviderActive, 1)
		if verdict == nil {
			check(nil, contract.ProviderActive, 0)
		} else {
			// A failed retirement keeps only this worker's claim; the provider keeps serving.
			check(verdict, contract.ProviderActive, 1)
		}
	}
}
