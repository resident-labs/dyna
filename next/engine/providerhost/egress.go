package providerhost

import (
	"context"
	"errors"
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

// Only a crashed engine leaves a socket behind. Don't displace another live
// listener or replace the directory already mounted in the runtime.
func listenEgress(dir string) (net.Listener, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("missing private provider socket directory")
	}
	path := filepath.Join(dir, provider.EgressSocket)
	info, err = os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSocket != 0 {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, errors.New("provider egress already served")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", path)
}

// Each CLI provider has one exit for its current activation. It has no session
// identity and carries no engine requests, model proxy or credentials.
type exit struct {
	activation private.Activation
	links      int
	cancel     context.CancelFunc
	done       chan struct{}
}

func (s *Supervisor) acquireEgress(a private.Activation, public egress.Dial) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	current := s.exits[a.Provider]
	if current == nil {
		dir, err := egressDir(a)
		if err != nil {
			return nil, err
		}
		listener, err := listenEgress(dir)
		if err != nil {
			return nil, err
		}
		dial := func(ctx context.Context, network, address string) (net.Conn, error) {
			// Serve already enforces CONNECT on port 443.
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
		ctx, cancel := context.WithCancel(context.Background())
		current = &exit{activation: a, cancel: cancel, done: make(chan struct{})}
		if s.exits == nil {
			s.exits = make(map[contract.AccountProvider]*exit)
		}
		s.exits[a.Provider] = current
		go func() {
			defer close(current.done)
			_ = egress.Serve(ctx, []net.Listener{listener}, dial)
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
			s.stopEgress(current)
		}
	}, nil
}

func (s *Supervisor) stopEgress(current *exit) {
	current.cancel()
	<-current.done
	delete(s.exits, current.activation.Provider)
}
