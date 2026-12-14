package providerhost

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box/egress"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func egressDir(a private.Activation) (string, error) {
	root := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(root) || strings.Contains(root, ":") {
		return "", errors.New("invalid provider runtime directory")
	}
	dir := filepath.Join(root, "dyna-egress-"+identity(a)[:32])
	if len(filepath.Join(dir, provider.EgressSocket)) >= 108 {
		return "", errors.New("provider socket path too long")
	}
	return dir, nil
}

// Each CLI provider has one exit for its current activation. It has no session
// identity and carries no engine requests, model proxy or credentials.
type exit struct {
	activation private.Activation
	links      int
	cancel     context.CancelFunc
	done       chan struct{}
}

func (s *Supervisor) acquireEgress(ctx context.Context, a private.Activation, public egress.Dial) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdown {
		return nil, context.Canceled
	}
	if s.ActivationServes == nil {
		return nil, errors.New("provider egress has no activation gate")
	}
	var allowed func(string) (string, bool)
	switch a.Provider {
	case contract.ProviderAgy:
		allowed = contract.AgyExitHost
	case contract.ProviderVibe:
		allowed = func(host string) (string, bool) {
			const api = "api.mistral.ai"
			return api, strings.ToLower(strings.TrimSuffix(host, ".")) == api
		}
	default:
		return nil, egress.ErrRefused
	}
	if a.Generation <= s.revoked[a.Provider] {
		return nil, ErrRuntimeLost
	}
	current := s.exits[a.Provider]
	if current == nil {
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if serves, err := s.ActivationServes(check, a); err != nil || !serves {
			return nil, egress.ErrRefused
		}
		unit, err := s.egressUnit(a)
		if err != nil {
			return nil, err
		}
		root, err := os.Lstat(filepath.Dir(unit.gate))
		if err != nil || !root.IsDir() || root.Mode().Perm() != 0700 || root.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return nil, errors.New("missing private provider runtime directory")
		}
		if err := unit.start(check, s.Binary); err != nil {
			return nil, err
		}
		if err := clearStaleSocket("unixpacket", unit.gate); err != nil {
			return nil, err
		}
		listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: unit.gate, Net: "unixpacket"})
		if err != nil {
			return nil, err
		}
		dial := func(ctx context.Context, network, address string) (net.Conn, error) {
			// The private gate enforces port 443 before invoking this dial.
			host, port, _ := net.SplitHostPort(address)
			host, ok := allowed(host)
			if !ok {
				return nil, egress.ErrRefused
			}
			if serves, err := s.ActivationServes(ctx, a); err != nil || !serves {
				return nil, egress.ErrRefused
			}
			// Resolve the exact allowlisted name without trying a DNS search suffix.
			return public(ctx, network, net.JoinHostPort(host+".", port))
		}
		gateCtx, stop := context.WithCancel(context.Background())
		current = &exit{activation: a, cancel: stop, done: make(chan struct{})}
		if s.exits == nil {
			s.exits = make(map[contract.AccountProvider]*exit)
		}
		s.exits[a.Provider] = current
		go func() {
			defer close(current.done)
			serveGate(gateCtx, listener, dial)
		}()
	} else if current.activation != a {
		return nil, ErrRuntimeLost
	}
	select {
	case <-current.done:
		return nil, ErrRuntimeLost
	default:
	}
	current.links++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		current.links--
		if current.links == 0 && s.exits[a.Provider] == current {
			s.closeGate(current)
		}
	}, nil
}

// A transport flap or engine exit withdraws authority for new CONNECTs.
// The activation's socket and existing streams belong to the helper.
func (s *Supervisor) closeGate(current *exit) {
	current.cancel()
	<-current.done
	delete(s.exits, current.activation.Provider)
}

// Revoke joins all tunnels, even on a fresh engine with no attached workers.
func (s *Supervisor) Revoke(a private.Activation) error {
	if a.Provider != contract.ProviderAgy && a.Provider != contract.ProviderVibe {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fence delayed LinkReady before attempting stop. A failed stop can
	// be retried, and an older worker retirement cannot undo this fence.
	if s.revoked == nil {
		s.revoked = make(map[contract.AccountProvider]int64)
	}
	s.revoked[a.Provider] = max(s.revoked[a.Provider], a.Generation)
	if current := s.exits[a.Provider]; current != nil && current.activation == a {
		s.closeGate(current)
	}
	unit, err := s.egressUnit(a)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := unit.stop(ctx); err != nil {
		slog.Error("failed to revoke provider egress", "provider", a.Provider, "generation", a.Generation, "error", err)
		return err
	}
	return nil
}
