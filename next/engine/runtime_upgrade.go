package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

type UpgradeSupervisor interface {
	CheckScratch() error
	ProbePublished(context.Context, private.Activation) error
	StopPublished(context.Context, private.Activation) error
	Stop(context.Context, private.Activation) error
	Start(context.Context, private.Activation) error
}

// UpgradeRuntimes is a startup barrier. No account model route, dispatch,
// recovery or socket is running. After a crash the launch record is authority
// for the one runtime that might exist. Never retry an uncertain launch with
// the same generation, even if the account has not changed.
func UpgradeRuntimes(ctx context.Context, st *store.Store, host UpgradeSupervisor, major int, artifact string) error {
	sources, err := st.RuntimeUpgradeSources(ctx, major, artifact)
	if err != nil || len(sources) == 0 {
		return err
	}
	snapshot, err := st.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	for _, source := range sources {
		row := snapshot.Providers[source.Provider]
		if row.Account != source.Account || row.Generation < source.Generation {
			return store.ErrAdmissionStale
		}
		if row.Serving() && row.Generation > source.Generation {
			// A crash can leave a published successor dead before the other
			// providers are replaced. Retire only a proven loss, and require
			// its immutable receipt again before starting a new generation.
			err := host.ProbePublished(ctx, row.Activation)
			if err == nil {
				continue
			}
			if !errors.Is(err, providerhost.ErrRuntimeLost) {
				return fmt.Errorf("runtime upgrade: verifying %s generation %d: %w", row.Provider, row.Generation, err)
			}
		}
		// Protect the original pin before journaling a switch. On recovery
		// an uncertain successor may itself consume the missing space, so
		// clean it up first and check pressure before the next launch.
		if row.Live == source {
			if err := host.CheckScratch(); err != nil {
				return err
			}
		}
		before, attempt, err := st.BeginLostRuntimeSwitch(ctx, row.Activation, time.Now())
		if err != nil {
			return err
		}
		if before.Live.Account != "" {
			stop := host.Stop
			if before.Live == row.Activation {
				stop = host.StopPublished
			}
			if err := stop(ctx, before.Live); err != nil {
				return fmt.Errorf("runtime upgrade: stopping %s generation %d: %w", source.Provider, before.Live.Generation, err)
			}
			if err := st.ProviderRuntimeStopped(ctx, before.Live, time.Now()); err != nil {
				return err
			}
		}
		if row.Live != source {
			if err := host.CheckScratch(); err != nil {
				return err
			}
		}
		if err := st.ProviderRuntimeStarting(ctx, attempt, time.Now()); err != nil {
			return err
		}
		if err := host.Start(ctx, attempt); err != nil {
			return fmt.Errorf("runtime upgrade: starting %s generation %d: %w", source.Provider, attempt.Generation, err)
		}
		if err := st.PublishProviderActivation(ctx, attempt, time.Now()); err != nil {
			return err
		}
	}
	return st.FinishRuntimeUpgrade(ctx, major, artifact, host.ProbePublished)
}
