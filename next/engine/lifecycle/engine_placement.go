package lifecycle

import (
	"context"
	"slices"
	"sync"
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

// PlacementConsumer identifies a source of fresh placement requests.
type PlacementConsumer int

const (
	sessionPlacement PlacementConsumer = iota
	RunPlacement
	ReplacementPlacement
	consumers
)

const placementInterval = 10 * time.Second

type enginePlacement struct {
	observer PlacementObserver
	attempts [consumers]struct {
		active atomic.Bool
		next   time.Time // only the active caller reads and writes its own clock
	}
	mu           sync.Mutex // protects the slot and turn only, never a read or observation
	busy         bool
	turn         PlacementConsumer
	waitingUntil [consumers]time.Time
}

// On collision give the next turn to a different consumer. Remember only
// demand, not a waiting caller or a proof. Expire it after a missed tick so
// a one-shot replacement or a vanished request cannot strand the slot.
func (e *enginePlacement) try(c PlacementConsumer, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.waitingUntil[c] = now.Add(2 * placementInterval)
	if e.busy {
		return false
	}
	for !now.Before(e.waitingUntil[e.turn]) {
		e.turn = (e.turn + 1) % consumers
	}
	if e.turn != c {
		return false
	}
	e.waitingUntil[c] = time.Time{}
	e.turn = (c + 1) % consumers
	e.busy = true
	return true
}

// SetPlacementObserver supplies fresh proof for the engine machine. Without
// it a held engine is never eligible, including for warm wakes.
func (r *Reconciler) SetPlacementObserver(observer PlacementObserver) { r.engine.observer = observer }

// ObservePlacement is called once per pass before taking pass or admission.
// A burst of kicks must not queue inventories behind the host or starve its
// heartbeat. Limit attempts, never share a successful observation.
func (r *Reconciler) ObservePlacement(ctx context.Context, c PlacementConsumer, needed func(context.Context, box.Host) bool) *store.EnginePlacement {
	e := &r.engine
	attempt := &e.attempts[c]
	if e.observer == nil || !attempt.active.CompareAndSwap(false, true) {
		return nil
	}
	defer attempt.active.Store(false)
	now := r.now()
	if now.Before(attempt.next) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	name, err := r.store.PlacementEngine(ctx)
	if err != nil || name == "" {
		return nil
	}
	hosts, err := r.store.Hosts(ctx)
	if err != nil {
		return nil
	}
	i := slices.IndexFunc(hosts, func(h box.Host) bool { return h.Name == name })
	if i < 0 {
		return nil
	}
	host := hosts[i]
	host.Health = e.observer.ProbeHealth(name)
	if r.hostMemory != nil {
		host.MemUsed = r.hostMemory(name)
	}
	if !needed(ctx, host) || ctx.Err() != nil || !e.try(c, r.now()) {
		return nil
	}
	defer func() {
		e.mu.Lock()
		e.busy = false
		e.mu.Unlock()
	}()
	if c != ReplacementPlacement {
		attempt.next = now.Add(placementInterval)
	}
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

// Observation skips hosts that cannot fit the request. Preserve that reason
// when filtering the engine left no ready host. If the box could fit, defer
// instead: missing proof must not spend a retry or request a paid pool node.
func engineWaitReason(hosts []box.Host, all []box.Box, row store.LifecycleBox, reason box.PendingReason) box.PendingReason {
	for _, h := range hosts {
		if (h.EngineHost == nil || *h.EngineHost) && row.RetryHost != h.Name {
			h.Health = contract.HostHealthy
			possible := box.Admit([]box.Host{h}, all, row.Box, row.Only...)
			if possible.Host != "" {
				return ""
			}
			if h.EngineHost != nil && reason == box.PendingNoReadyHost {
				reason = possible.Reason
			}
		}
	}
	return reason
}

func fitsRoom(row store.LifecycleBox, all []box.Box, holds []box.ServiceHold) bool {
	// A service counts at 1x against the room's limits, four quarters of a box's size.
	cpuMilli, memory := box.RoomQuarters(row.Room, all, holds, row.ID, "")
	cpuMilli += int64(row.Size.CPUs) * 1000
	memory += row.Size.MemBytes
	return (row.Limits.CPUs <= 0 || cpuMilli <= 4000*int64(row.Limits.CPUs)) && (row.Limits.MemBytes <= 0 || memory <= 4*row.Limits.MemBytes)
}

func (r *Reconciler) observeWaitingBoxes(ctx context.Context) *store.EnginePlacement {
	return r.ObservePlacement(ctx, sessionPlacement, func(ctx context.Context, host box.Host) bool {
		rows, err := r.store.LifecycleBoxes(ctx)
		if err != nil {
			return false
		}
		holds, err := r.store.ServiceHolds(ctx)
		if err != nil {
			return false
		}
		all := r.RunnerBoxes()
		for _, row := range rows {
			all = append(all, row.Box)
		}
		now := r.now()
		return slices.ContainsFunc(rows, func(row store.LifecycleBox) bool {
			return row.Want == store.WantRun && !row.Paused && !row.Deleting && !row.DueAt.After(now) &&
				(row.State == contract.BoxPending || row.State == contract.BoxStopped) && row.RetryHost != host.Name &&
				fitsRoom(row, all, holds) && box.Admit([]box.Host{host}, all, row.Box, row.Only...).Host != ""
		})
	})
}
