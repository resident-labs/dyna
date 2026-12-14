package engine

import (
	"context"
	"errors"
	"log/slog"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

// Cleanup is durable: the database retains the claim until the supervisor
// confirms retirement. A wake needn't identify the transaction that caused it.
func (s *Service) reapWorkers() {
	select {
	case s.runtime.reap <- struct{}{}:
	default:
	}
}

func (s *Service) runRetirements(ctx context.Context) {
	for {
		if err := s.retireWorkers(ctx, "", ""); err != nil && ctx.Err() == nil {
			slog.Error("retiring provider workers", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.runtime.reap:
		}
	}
}

// At a bind, only this conversation's predecessor is a barrier. A held
// provider must not delay unrelated conversations in the same session.
// Concurrent retire requests join at the supervisor, including late launches
// after the claim but before the first attach (the host tombstones the key).
func (s *Service) retireWorkers(ctx context.Context, session contract.SessionID, agent string) error {
	workers, err := s.store.RetiringWorkers(ctx, session)
	if err != nil || len(workers) == 0 {
		return err
	}
	snapshot, err := s.store.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, w := range workers {
		if session != "" && w.Agent != agent {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		row, ok := snapshot.Providers[w.Activation.Provider]
		switch {
		case !ok || row.Generation < w.Activation.Generation || row.Generation == w.Activation.Generation && row.Account != w.Activation.Account:
			failures = errors.Join(failures, providerhost.ErrRuntimeLost)
			continue
		case row.Generation > w.Activation.Generation:
			// Publishing a later generation required a verified container stop.
		case row.State == contract.ProviderHeld && row.Generation > 0 && row.Live == (private.Activation{}):
			// Only a confirmed runtime stop clears Live after publication.
			// The owner need not reactivate this provider to use another.
		case row.State != contract.ProviderActive && row.State != contract.ProviderDraining:
			failures = errors.Join(failures, providerhost.ErrRetirementUnconfirmed)
			continue
		default:
			if err := s.runtime.host.Retire(ctx, w.Activation, w.Session, w.Generation); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// Only a failed lookup is known not to have sent a retire.
				// Keep the claim and block this bind, not the whole provider.
				if err == providerhost.ErrDisconnected {
					failures = errors.Join(failures, err)
					continue
				}
				hold := s.providerGate.HoldActivation(ctx, w.Activation, providerhost.ErrRetirementUnconfirmed.Error())
				failures = errors.Join(failures, err, hold)
				continue
			}
		}
		failures = errors.Join(failures, s.store.ForgetWorker(ctx, w))
	}
	return failures
}
