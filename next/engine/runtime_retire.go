package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/resident-labs/dyna/contract"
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

// retryRetirement is how long a worker whose retirement failed waits for the next attempt when nothing else wakes the loop.
const retryRetirement = time.Minute

// runRetirements retires workers in the background. No conversation waits for it: the generation fence on every runtime
// request already keeps a worker that outlived its conversation from acting on anything.
func (s *Service) runRetirements(ctx context.Context) {
	for {
		var retry <-chan time.Time
		if err := s.retireWorkers(ctx, ""); err != nil && ctx.Err() == nil {
			slog.Warn("provider workers not retired yet", "err", err)
			retry = time.After(retryRetirement)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.runtime.reap:
		case <-retry:
		}
	}
}

// retireWorkers asks each worker claim without a conversation, of session or of every session, to end. A worker its runtime
// no longer has is gone with it. Any other failure keeps the claim for the next attempt and never changes the provider.
func (s *Service) retireWorkers(ctx context.Context, session contract.SessionID) error {
	workers, err := s.store.RetiringWorkers(ctx, session)
	if err != nil {
		return err
	}
	var failures error
	for _, w := range workers {
		err := s.runtime.host.Retire(ctx, w.Activation, w.Session, w.Generation)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, providerhost.ErrRuntimeLost) {
			failures = errors.Join(failures, fmt.Errorf("session %s generation %s on %s %d: %w", w.Session, w.Generation, w.Activation.Provider, w.Activation.Generation, err))
			continue
		}
		failures = errors.Join(failures, s.store.ForgetWorker(ctx, w))
	}
	return failures
}
