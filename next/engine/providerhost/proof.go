package providerhost

import (
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract/private"
)

// agyBoot is never reconstructed from a name, label or on-disk receipt. Only
// the engine that launched this process can attest to it. Protected by mu.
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
