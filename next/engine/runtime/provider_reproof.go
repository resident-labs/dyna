package runtime

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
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
	return p.observe(ctx, admission, &providerObservation{})
}

type providerObservation struct {
	witness store.AgyReproof
	revoked <-chan struct{}
}

func (o providerObservation) current() bool {
	select {
	case <-o.revoked:
		return false
	default:
		return true
	}
}

func (p providerReproof) observe(ctx context.Context, admission box.AgyAdmission, o *providerObservation) (podman.ProviderProof, func() error, error) {
	if p.snapshot == nil {
		return podman.ProviderProof{}, nil, errors.New("provider proof unavailable")
	}
	before, err := p.snapshot(ctx, admission)
	if err != nil {
		return podman.ProviderProof{}, nil, err
	}
	var observed podman.ProviderProof
	o.witness = before
	if before.Activation != (private.Activation{}) {
		observed, o.revoked, err = p.boot(before.Activation)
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
		if !o.current() {
			return errors.New("provider boot revoked during inspection")
		}
		return nil
	}, nil
}

// ObservePlacement returns only what the one physical check observed, not a
// second snapshot assembled afterwards. Never construct or restore a master
// for speculative placement. Actual host operations prove again at use.
func (b *Boxes) ObservePlacement(ctx context.Context, host contract.HostName) (*store.EnginePlacement, error) {
	b.mu.Lock()
	h := b.hosts[host]
	b.mu.Unlock()
	if h == nil {
		return nil, errors.New("no established driver for placement")
	}
	a, _, err := b.Store.AgyAdmission(ctx, host, false)
	if err != nil {
		return nil, err
	}
	var o providerObservation
	stamp, err := h.ObservePlacement(ctx, a, func(ctx context.Context, current box.AgyAdmission) (podman.ProviderProof, func() error, error) {
		return b.providerProof.observe(ctx, current, &o)
	})
	if err != nil {
		return nil, err
	}
	return store.NewEnginePlacement(host, a, o.witness, func() bool { return stamp.Current() && o.current() }), nil
}

// Startup is single-threaded. Only the published, fenced activation may be
// reauthenticated. Unfinished switches are held by RecoverProviderSwitches.
func restoreAgy(ctx context.Context, st *store.Store, restore func(context.Context, private.Activation) error) error {
	// Legacy verified hosts need strict inventory even to identify the
	// engine after restart. Preserve that recovery path without exceptions.
	fence, _, err := st.AgyCutover(ctx)
	if err != nil {
		return err
	}
	if !fence.Isolated {
		return st.HoldAgyOnEngineHost(ctx, time.Now())
	}
	state, err := st.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	if !state.AgyServing {
		return nil
	}
	// The isolated cutover never uses this proof for host placement, and each
	// link still checks the container ID and boot receipt. A deploy replaces
	// the mounted engine binary, so the proof fails after every restart; keep
	// serving like any PiG provider instead of holding Antigravity.
	a := state.Providers[contract.ProviderAgy].Activation
	if err := restore(ctx, a); err != nil {
		log.Printf("provider agy: generation %d not reproven after restart; serving on its receipt: %v", a.Generation, err)
	}
	return nil
}
