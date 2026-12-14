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
// cutover is empty, else for the held cutover. Each comes from the host's own inventory over its registered SSH master,
// with each workspace that holds inert legacy agy state, never from what the store remembers of earlier machines under
// that name. A cached driver or heartbeat is not proof of registration, identity or retirement.
func (b *Boxes) Verify(ctx context.Context, cutover string, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
	held, begun, err := b.Store.AgyCutover(ctx)
	if err != nil {
		return nil, err
	}
	if cutover == "" && begun || cutover != "" && (!begun || held.Verified || held.ID != cutover) {
		return nil, errors.New("no matching agy cutover hold")
	}
	type binding struct {
		host       *podman.Host
		generation uint64
	}
	open := snapshot.Open()
	bindings := make([]binding, len(open))
	evidence := make([]store.AgyHostEvidence, len(open))
	for i, registration := range open {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := registration.Host
		e := &evidence[i]
		e.Registration, e.Host = registration.ID, name
		// b.host can start a heartbeat and recover a lost route. A read-only
		// inspection must not do either, or follow a replacement by name.
		b.mu.Lock()
		host := b.hosts[name]
		b.mu.Unlock()
		if host == nil || !host.Registered(registration.ID, registration.SSH) {
			e.Detail = "registered host is unavailable"
			continue
		}
		bindings[i] = binding{host, host.Generation()}
		probe, cancel := context.WithTimeout(ctx, time.Minute)
		e.Retained, err = host.InspectAgy(probe, registration.SSH, cutover)
		cancel()
		if err != nil {
			e.Detail = err.Error()
			continue
		}
		e.Verified, e.Detail = true, fmt.Sprintf("%d workspaces hold inert legacy agy state", len(e.Retained))
	}
	// A master may have changed while a later host was being inspected.
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, binding := range bindings {
		e := &evidence[i]
		if e.Verified && (b.hosts[e.Host] != binding.host || binding.host.Generation() != binding.generation) {
			e.Verified, e.Retained, e.Detail = false, nil, "host connection changed during inventory"
		}
	}
	return evidence, nil
}

// AgyPlaceable is the host's current store fence, and an error unless the host may take new work under it now: once the
// Antigravity cutover began, only through a driver whose SSH master is proven under that fence. It reaches no host and
// returns with no lock held. Placement holds admission through its write; replacement also compares the fence in its write.
func (b *Boxes) AgyPlaceable(ctx context.Context, host contract.HostName) (box.AgyAdmission, error) {
	a, _, err := b.Store.AgyAdmission(ctx, host, false)
	if err != nil || a.Cutover == "" {
		return a, err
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
// use this one mount decision until the host has finished starting the box.
type boxLaunch struct {
	legacyAgy bool
	start     func(context.Context, contract.BoxID) error
	release   func()
}

func (b *Boxes) boxLaunch(ctx context.Context, h *podman.Host, profile contract.ProfileName) (boxLaunch, error) {
	cutover, release, err := b.Store.BoxCutover(ctx)
	if err != nil {
		return boxLaunch{}, err
	}
	if cutover == "" {
		return boxLaunch{legacyAgy: b.Pressure != nil && b.Pressure.AgyProfile(profile), start: h.StartContainer, release: release}, nil
	}
	if err := h.RequireAgyRetired(ctx, cutover); err != nil {
		release()
		return boxLaunch{}, fmt.Errorf("host quarantined until legacy agy is verified retired: %w", err)
	}
	return boxLaunch{start: h.StartRetiredContainer, release: release}, nil
}
