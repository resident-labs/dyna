// Package storetest drives the store through the steps a provider switch takes, for tests of what depends on an activation.
package storetest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// Activate makes account its provider's active account through the store's steps of a switch, as the engine takes them
// with a runtime that starts and stops at once: a held provider's recorded runtime is recorded stopped first, then the
// switch begins, its route closes if it drained, the old runtime is recorded stopped, the new one recorded, and it is
// published. It returns the new activation.
func Activate(t testing.TB, st *store.Store, provider contract.AccountProvider, account contract.AccountID) private.Activation {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	snapshot, err := st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snapshot.Providers[provider]; row.State == contract.ProviderHeld && row.Live.Account != "" {
		if err := st.ProviderRuntimeStopped(ctx, row.Live, now); err != nil {
			t.Fatal(err)
		}
	}
	before, attempt, err := st.BeginProviderSwitch(ctx, store.LegacyRoutes{}, provider, account, now)
	if err != nil {
		t.Fatal(err)
	}
	if before.State != contract.ProviderHeld {
		if err := st.CloseProviderRoute(ctx, attempt, now); err != nil {
			t.Fatal(err)
		}
	}
	if before.Live.Account != "" {
		if err := st.ProviderRuntimeStopped(ctx, before.Live, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ProviderRuntimeStarting(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PublishProviderActivation(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	return attempt
}

// ActivateIsolatedAgy publishes a first isolated activation with no live provider calls.
func ActivateIsolatedAgy(t testing.TB, st *store.Store, account contract.AccountID) private.Activation {
	t.Helper()
	ctx, now := t.Context(), time.Now()
	_, a, err := st.BeginIsolatedAgySwitch(ctx, account, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CloseProviderRoute(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if err := st.ProviderRuntimeStarting(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PublishProviderActivation(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	return a
}

// Hold holds a's provider as a switch that stopped short leaves it: nothing of the provider is admitted or served, and a
// stays recorded as the runtime that may still run. A stale activation changes nothing.
func Hold(t testing.TB, st *store.Store, a private.Activation) {
	t.Helper()
	err := st.Write(t.Context(), func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE provider_activations SET state=?,detail='held for a test' WHERE provider=? AND account=? AND generation=? AND state IN (?,?)", contract.ProviderHeld, a.Provider, a.Account, a.Generation, contract.ProviderActive, contract.ProviderDraining)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.Exec("UPDATE provider_activation_seq SET revision=revision+1 WHERE one=1")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
