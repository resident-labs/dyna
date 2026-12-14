package lifecycle

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// PlacementObserver inspects the established engine driver, not a host name
// from a heartbeat. ProbeHealth is only the measured load, never permission.
type PlacementObserver interface {
	ObservePlacement(context.Context, contract.HostName) (*store.EnginePlacement, error)
	ProbeHealth(contract.HostName) contract.HostHealth
}

type enginePlacement struct {
	observer PlacementObserver
	busy     atomic.Bool
	next     time.Time // only the active observer reads and writes this
}

// SetPlacementObserver is deliberately not wired at startup. Without an
// observer a held engine is never eligible, including for warm wakes.
func (r *Reconciler) SetPlacementObserver(observer PlacementObserver) { r.engine.observer = observer }

// ObservePlacement is called once per pass before taking pass or admission.
// A burst of kicks must not queue inventories behind the host or starve its
// heartbeat. Limit attempts, never share a successful observation.
func (r *Reconciler) ObservePlacement(ctx context.Context, needed func(contract.HostName) bool) *store.EnginePlacement {
	e := &r.engine
	if e.observer == nil || !e.busy.CompareAndSwap(false, true) {
		return nil
	}
	defer e.busy.Store(false)
	now := r.now()
	if now.Before(e.next) {
		return nil
	}
	name, err := r.store.PlacementEngine(ctx)
	if err != nil || name == "" || !needed(name) {
		return nil
	}
	e.next = now.Add(10 * time.Second)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, err := e.observer.ObservePlacement(ctx, name)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	return p
}

// PlacementHosts filters only the assignment snapshot. Cleanup, existing
// holds and host reachability still need the complete set of hosts. Degrading
// an unproven host is insufficient: Admit allows a degraded warm wake.
func (r *Reconciler) PlacementHosts(ctx context.Context, hosts []box.Host, p *store.EnginePlacement) ([]box.Host, error) {
	if _, held, err := r.store.AgyCutover(ctx); err != nil || !held {
		return hosts, err
	}
	if p != nil {
		ok, err := r.store.CheckEnginePlacement(ctx, p)
		if err != nil {
			return nil, err
		}
		if !ok {
			p = nil
		}
	}
	ready := make([]box.Host, 0, len(hosts))
	for _, h := range hosts {
		if h.EngineHost == nil {
			continue
		}
		if *h.EngineHost {
			if p == nil || h.Name != p.Host() {
				continue
			}
			h.Health = r.engine.observer.ProbeHealth(h.Name)
		}
		ready = append(ready, h)
	}
	return ready, nil
}

// A speculative miss must not consume the one retry on a different host
// or ask for a paid pool node when only proof, not capacity, was missing.
func deferredForEngine(hosts []box.Host, all []box.Box, row store.LifecycleBox) bool {
	for _, h := range hosts {
		if (h.EngineHost == nil || *h.EngineHost) && row.RetryHost != h.Name {
			h.Health = contract.HostHealthy
			if box.Admit([]box.Host{h}, all, row.Box, row.Only...).Host != "" {
				return true
			}
		}
	}
	return false
}

func (r *Reconciler) observeWaitingBoxes(ctx context.Context) *store.EnginePlacement {
	return r.ObservePlacement(ctx, func(name contract.HostName) bool {
		rows, err := r.store.LifecycleBoxes(ctx)
		if err != nil {
			return false
		}
		now := r.now()
		return slices.ContainsFunc(rows, func(row store.LifecycleBox) bool {
			return row.Want == store.WantRun && !row.Paused && !row.Deleting && !row.DueAt.After(now) &&
				(row.State == contract.BoxPending || row.State == contract.BoxStopped) && row.RetryHost != name &&
				(row.Host == name || row.Host == "" && (len(row.Only) == 0 || slices.Contains(row.Only, string(name))))
		})
	})
}
