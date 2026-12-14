package providerhost

import (
	"context"
	"os/exec"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// agyBoot requires two matching live observations bracketing a boot probe.
// Protected by mu.
type agyBoot struct {
	activation private.Activation
	proof      podman.ProviderProof
	revoked    chan struct{}
}

// AgyProof returns the local half of a single reproof, never permission to
// skip inventory. The caller must establish the active published generation
// before collection and recheck it and the revocation signal afterwards.
func (s *Supervisor) AgyProof(a private.Activation) (podman.ProviderProof, <-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agy == nil || s.agy.activation != a || s.agy.proof == (podman.ProviderProof{}) {
		return podman.ProviderProof{}, nil, ErrRuntimeLost
	}
	return s.agy.proof, s.agy.revoked, nil
}

// RestoreAgy runs only at startup, before opening the engine to any callers.
// It never starts a container, changes sign-in state or connects a worker.
// An old receipt already pins the immutable container ID and random runtime
// boot. Upgrade it only after proving both and the full isolation contract.
func (s *Supervisor) RestoreAgy(ctx context.Context, a private.Activation) error {
	if a.Provider != contract.ProviderAgy {
		return ErrRuntimeLost
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	original, boot, digest, err := s.readBoot(a)
	if err != nil || original == "" {
		return ErrRuntimeLost
	}
	id, running, err := lookup(ctx, a)
	if err != nil || !running || id != original {
		return ErrRuntimeLost
	}
	dir, err := egressDir(a)
	if err != nil {
		return ErrRuntimeLost
	}
	spec := podman.ProviderSpec{ID: id, Name: name(a), ActivationLabel: identity(a), ReadOnlyBinds: map[string]string{
		runtimeBinary: s.Binary, box.AgyBinary: s.Layout.HostAgyBinary(), provider.TokenPath: s.Layout.HostAgyToken(string(a.Account)), provider.EgressDir: dir,
	}}
	proof, err := podman.RecaptureProvider(ctx, spec)
	if err != nil || digest != "" && digest != proof.Digest() {
		return ErrRuntimeLost
	}
	got, err := exec.CommandContext(ctx, "podman", "exec", id, runtimeBinary, "provider-link", "probe").Output()
	if err != nil || string(got) != boot {
		return ErrRuntimeLost
	}
	after, err := podman.RecaptureProvider(ctx, spec)
	if err != nil || after != proof {
		return ErrRuntimeLost
	}
	if digest == "" {
		if err := s.recordBoot(a, "agy2 "+proof.Digest()+" "+id+" "+boot, true); err != nil {
			return ErrRuntimeLost
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agy != nil {
		return ErrRuntimeLost
	}
	s.agy = &agyBoot{activation: a, proof: proof, revoked: make(chan struct{})}
	return nil
}
