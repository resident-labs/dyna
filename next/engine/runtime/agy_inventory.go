package runtime

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// Verify collects fresh read-only evidence for a held agy cutover. A cached
// driver or heartbeat is not proof of registration, identity or retirement.
func (b *Boxes) Verify(ctx context.Context, cutover string) ([]store.AgyHostEvidence, error) {
	held, begun, err := b.Store.AgyCutover(ctx)
	if err != nil {
		return nil, err
	}
	if !begun || held.Verified || held.ID != cutover {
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
	for _, name := range slices.Sorted(maps.Keys(inventory)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e := store.AgyHostEvidence{Host: name}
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
