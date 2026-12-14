package runtime

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// providerReproof joins the store's published activation and exact registration
// with the launch that this engine observed. The driver pins its own master.
// No registry lock, transaction or supervisor lock spans the physical check.
type providerReproof struct {
	snapshot func(context.Context, box.AgyAdmission) (store.AgyReproof, error)
	boot     func(private.Activation) (podman.ProviderProof, <-chan struct{}, error)
}

// begin runs only for engine-as-compute reproof. A zero activation permits
// ordinary strict inventory, never an exception for a provider container.
func (p providerReproof) begin(ctx context.Context, admission box.AgyAdmission) (podman.ProviderProof, func() error, error) {
	before, err := p.snapshot(ctx, admission)
	if err != nil {
		return podman.ProviderProof{}, nil, err
	}
	var observed podman.ProviderProof
	var revoked <-chan struct{}
	if before.Activation != (private.Activation{}) {
		observed, revoked, err = p.boot(before.Activation)
		if err != nil {
			return podman.ProviderProof{}, nil, err
		}
	}
	return observed, func() error {
		after, err := p.snapshot(ctx, admission)
		if err != nil {
			return err
		}
		if before != after {
			return errors.New("provider registration or activation changed during inspection")
		}
		select {
		case <-revoked:
			return errors.New("provider boot revoked during inspection")
		default:
			return nil
		}
	}, nil
}
