package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// Verify collects fresh read-only evidence, one entry per open registration in snapshot: before the cutover begins when
// cutover is empty, else for the held cutover. Compute needs physical inventory; a host-command-only role needs a fresh,
// distinct non-engine identity over its registered SSH master. Evidence comes from that observation,
// with each workspace that holds inert legacy agy state, never from what the store remembers of earlier machines under
// that name. A cached driver or heartbeat is not proof of registration, identity or retirement.
func (b *Boxes) Verify(ctx context.Context, cutover string, snapshot store.HostRegistrationSnapshot, hostLimit time.Duration) ([]store.AgyHostEvidence, error) {
	held, begun, err := b.Store.AgyCutover(ctx)
	if err != nil {
		return nil, err
	}
	if cutover == "" && begun && !held.Isolated || cutover != "" && (!begun || held.Verified || held.Isolated || held.ID != cutover) {
		return nil, errors.New("no matching agy cutover hold")
	}
	open := snapshot.Open()
	inspections := make([]podman.AgyInspection, len(open))
	evidence := make([]store.AgyHostEvidence, len(open))
	var local string
	identities := map[string]bool{}
	for i, registration := range open {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start := time.Now()
		name := registration.Host
		e := &evidence[i]
		e.Registration, e.Host = registration.ID, name
		// b.host can start a heartbeat and recover a lost route. A read-only
		// inspection must not do either, or follow a replacement by name.
		b.mu.Lock()
		host := b.hosts[name]
		b.mu.Unlock()
		if host == nil || !host.Registered(registration.ID, registration.SSH) {
			e.Stage, e.Detail = "registration", "registered host is unavailable"
			e.Elapsed = time.Since(start)
			continue
		}
		if registration.ExecConflict {
			e.Stage, e.Detail = "exec-role", "the exec-only role conflicts with registration or compute state"
			e.Elapsed = time.Since(start)
			continue
		}
		if registration.ExecOnly && local == "" {
			local, err = b.localMachineID()
			if err != nil {
				return nil, errors.New("engine identity unavailable for exec-only inventory")
			}
		}
		var id string
		probe, cancel := context.WithTimeout(ctx, hostLimit)
		if registration.ExecOnly {
			inspections[i], id, err = host.ObserveExecOnly(probe, registration.ID, registration.SSH)
		} else {
			inspections[i], err = host.InspectAgy(probe, registration.SSH, cutover)
		}
		e.Elapsed = time.Since(start)
		cancel()
		if err != nil {
			if registration.ExecOnly {
				e.Stage, e.Detail = "exec-identity", "exec-only identity unavailable"
			} else {
				e.Stage, e.Detail = podman.InventoryStage(err), err.Error()
			}
			continue
		}
		defer inspections[i].Release()
		if registration.ExecOnly {
			if id == local || identities[id] {
				return nil, errors.New("exec-only identity matches the engine or another exec-only registration")
			}
			identities[id] = true
			e.BindExecOnly(id)
			continue
		}
		e.Retained = inspections[i].Retained
		e.Verified, e.Detail = true, fmt.Sprintf("%d workspaces hold inert legacy agy state", len(e.Retained))
	}
	// Keep all observation pins until the entire batch is checked. A master
	// may be replaced behind its driver's back while inspecting a later host.
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, e := range evidence {
		if (e.Verified || e.ExecOnly()) && !inspections[i].Current(b.hosts[e.Host]) {
			return nil, fmt.Errorf("host %s connection changed during inventory", e.Host)
		}
	}
	return evidence, nil
}

// AgyPlaceable is the host's current store fence, and an error unless the host may take new work under it now: once the
// Antigravity cutover began, only through a driver whose SSH master is proven under that fence. It reaches no host and
// returns with no lock held. Placement holds admission through its write; replacement also compares the fence in its write.
func (b *Boxes) AgyPlaceable(ctx context.Context, host contract.HostName) (box.AgyAdmission, error) {
	a, _, err := b.Store.AgyAdmission(ctx, host, false)
	if err != nil {
		return a, err
	}
	if a.ExecOnly {
		return a, box.ErrExecOnly
	}
	if a.Cutover == "" {
		return a, nil
	}
	b.mu.Lock()
	h := b.hosts[host]
	b.mu.Unlock()
	if h == nil || !h.AgyProven(a) {
		return a, fmt.Errorf("host %s is held until its connection is proven free of legacy agy; try again shortly", host)
	}
	return a, nil
}

// All three launch paths (create, recreate, warm start including archive)
// use this one launch fence until the host has finished starting the box.
type boxLaunch struct {
	start   func(context.Context, contract.BoxID) error
	release func()
}

func (b *Boxes) boxLaunch(ctx context.Context, h *podman.Host) (boxLaunch, error) {
	cutover, release, err := b.Store.BoxCutover(ctx)
	if err != nil {
		return boxLaunch{}, err
	}
	if cutover == "" {
		return boxLaunch{start: h.StartContainer, release: release}, nil
	}
	if err := h.RequireAgyRetired(ctx, cutover); err != nil {
		release()
		return boxLaunch{}, fmt.Errorf("host quarantined until legacy agy is verified retired: %w", err)
	}
	// The launch lease pins the mode. In isolation the namespace guard
	// checks volume identity without banning historical workspace directories.
	a, err := h.CommandAdmission(ctx, "")
	if err != nil {
		release()
		return boxLaunch{}, err
	}
	if a.Isolated {
		return boxLaunch{start: h.StartContainer, release: release}, nil
	}
	return boxLaunch{start: h.StartRetiredContainer, release: release}, nil
}
