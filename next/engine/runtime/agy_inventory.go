package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// Verify collects fresh read-only evidence, one entry per open registration in
// snapshot: before the cutover begins when cutover is empty, else for the held
// cutover. A cached driver or heartbeat is not proof of registration, identity
// or retirement.
func (b *Boxes) Verify(ctx context.Context, cutover string, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
	held, begun, err := b.Store.AgyCutover(ctx)
	if err != nil {
		return nil, err
	}
	if cutover == "" && begun || cutover != "" && (!begun || held.Verified || held.ID != cutover) {
		return nil, errors.New("no matching agy cutover hold")
	}
	inventory, err := b.Store.AgyInventory(ctx)
	if err != nil {
		return nil, err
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
		history, found := inventory[registration.ID]
		// b.host can start a heartbeat and recover a lost route. A read-only
		// inspection must not do either, or follow a replacement by name.
		b.mu.Lock()
		host := b.hosts[name]
		b.mu.Unlock()
		if !found || host == nil {
			e.Detail = "registered host is unavailable"
			continue
		}
		bindings[i] = binding{host, host.Generation()}
		probe, cancel := context.WithTimeout(ctx, time.Minute)
		e.Detail, err = host.VerifyAgyRetired(probe, registration.SSH, cutover, history)
		cancel()
		if err != nil {
			e.Detail = err.Error()
		} else {
			e.Verified = true
		}
	}
	// A master may have changed while a later host was being inspected.
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, binding := range bindings {
		e := &evidence[i]
		if e.Verified && (b.hosts[e.Host] != binding.host || binding.host.Generation() != binding.generation) {
			e.Verified, e.Detail = false, "host connection changed during inventory"
		}
	}
	return evidence, nil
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
