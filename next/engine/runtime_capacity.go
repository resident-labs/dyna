package engine

import (
	"context"
	"math/rand/v2"
	"time"
)

// Pace one admission, not an active stream. Jitter keeps a full provider's
// waiters from all launching a link process at the same time on every retry.
type runtimeCapacityRetry struct {
	delay time.Duration
	stop  <-chan struct{}
}

func (r *runtimeCapacityRetry) wait(ctx context.Context) bool {
	r.delay = min(max(2*r.delay, time.Second), 15*time.Second)
	select {
	case <-ctx.Done():
		return false
	case <-r.stop:
		// A repeated stop cannot bypass pacing if the launch was ambiguous.
		r.stop = nil
		return ctx.Err() == nil
	case <-time.After(r.delay - rand.N(r.delay/4)):
		return ctx.Err() == nil
	}
}
