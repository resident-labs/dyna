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
	hosts, err := b.Store.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	registered := make(map[contract.HostName]box.HostState)
	for _, h := range hosts {
		registered[h.Name] = h.State
	}
	var evidence []store.AgyHostEvidence
	for _, registration := range snapshot.Open() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := registration.Host
		e := store.AgyHostEvidence{Registration: registration.ID, Host: name}
		switch registered[name] {
		case box.HostReady, box.HostDraining:
			host, err := b.host(ctx, name)
			if err != nil {
				e.Detail = "host connection unavailable"
				break
			}
			probe, cancel := context.WithTimeout(ctx, time.Minute)
			e.Detail, err = host.VerifyAgyRetired(probe, cutover, inventory[name])
			cancel()
			if err != nil {
				e.Detail = err.Error()
			} else {
				e.Verified = true
			}
		default:
			e.Detail = "historical host missing, removed or unavailable"
		}
		evidence = append(evidence, e)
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
