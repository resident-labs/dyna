package providerhost

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// The test process stands in for the socket unit and passes its actual
// listener to the production helper. systemctl can stop only that helper.
const egressSystemctl = `#!/bin/sh
set -eu
cd "$FAKE_PODMAN"
case "$2" in
 is-active) test -f "$4.pid";;
 stop)
  test ! -f stop-fails || exit 1
  test -f "$3.pid" || exit 5
  kill "$(cat "$3.pid")"
  rm "$3.pid";;
 show) printf 'inactive\ninactive\n';;
 *) exit 1;;
esac
`

func fixtureEgress(t *testing.T, s *Supervisor, a private.Activation) egressUnit {
	t.Helper()
	unit, err := s.egressUnit(a)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: unit.socket})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	file, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	cmd := exec.Command(s.Binary, "provider-egress", unit.gate)
	cmd.ExtraFiles = []*os.File{file}
	cmd.Env = []string{}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if err := os.WriteFile(filepath.Join(s.Layout.Data, unit.name+".socket.pid"), fmt.Append(nil, cmd.Process.Pid), 0600); err != nil {
		t.Fatal(err)
	}
	return unit
}

func echoDial(t *testing.T) func() (net.Conn, error) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return func() (net.Conn, error) { return net.Dial("tcp4", listener.Addr().String()) }
}

func TestActivationOwnsOneExitAndRevokesOpenTunnels(t *testing.T) {
	s, a := fixture(t)
	a.Provider = contract.ProviderAgy
	dir, err := egressDir(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	unit := fixtureEgress(t, s, a)
	path := unit.socket
	echo := echoDial(t)
	other := a
	other.Generation--
	var gate, attempts atomic.Int32
	dial := func(_ context.Context, network, address string) (net.Conn, error) {
		attempts.Add(1)
		if network != "tcp" || address != "api.googleapis.com.:443" {
			t.Errorf("unexpected destination: %s %s", network, address)
			return nil, io.ErrClosedPipe
		}
		return echo()
	}
	if _, err := s.acquireEgress(t.Context(), a, dial); err == nil {
		t.Fatal("exit without a gate")
	}
	s.ActivationServes = func(_ context.Context, got private.Activation) (bool, error) {
		if got != a {
			t.Error("wrong gate identity")
		}
		switch gate.Load() {
		case 0:
			return true, nil
		case 1:
			return false, nil
		default:
			return true, errors.New("store unavailable")
		}
	}
	acquire := func() func() {
		release, err := s.acquireEgress(t.Context(), a, dial)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	t.Cleanup(func() { s.Revoke(a) })
	first, second := acquire(), acquire()
	if _, err := s.acquireEgress(t.Context(), other, dial); !errors.Is(err, ErrRuntimeLost) {
		t.Fatal("activation shared a foreign exit")
	}
	first()
	s.Revoke(other)
	for _, dest := range []string{"google.com.evil.invalid:443", "notgoogle.com:443", "bad..google.com:443", "127.0.0.1:443", "api.googleapis.com:80"} {
		connect(t, path, dest, "403").Close()
	}
	const allowed = "Api.Googleapis.Com.:443"
	tunnel := connect(t, path, allowed, "200")
	if _, err := io.WriteString(tunnel, "ping"); err != nil {
		t.Fatal(err)
	}
	var got [4]byte
	if _, err := io.ReadFull(tunnel, got[:]); err != nil || string(got[:]) != "ping" {
		t.Fatalf("echo %q: %v", got, err)
	}
	// Losing the final transport removes only dial authority. The same
	// stream survives both that flap and a fresh engine's adoption.
	second()
	if _, err := os.Lstat(unit.gate); !os.IsNotExist(err) {
		t.Fatal("left a gate without a worker")
	}
	if _, err := io.WriteString(tunnel, "more"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tunnel, got[:]); err != nil || string(got[:]) != "more" {
		t.Fatal("dropped active tunnel on link release", err)
	}
	release := acquire()
	gate.Store(1)
	connect(t, path, allowed, "403").Close()
	gate.Store(2)
	connect(t, path, allowed, "403").Close()
	if attempts.Load() != 1 {
		t.Fatalf("%d dials", attempts.Load())
	}
	// Even an incomplete request and an established tunnel must be joined.
	idle, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	s.CloseLinks()
	if _, err := s.acquireEgress(t.Context(), a, dial); !errors.Is(err, context.Canceled) {
		t.Fatal("late attachment opened a gate", err)
	}
	restarted := &Supervisor{Layout: s.Layout, Binary: s.Binary, ActivationServes: s.ActivationServes}
	if err := restarted.Revoke(a); err != nil {
		t.Fatal(err)
	}
	if _, err := tunnel.Read(got[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("tunnel survived fresh-engine revocation: %v", err)
	}
	release()
	gate.Store(0)
	if _, err := restarted.acquireEgress(t.Context(), a, dial); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("reopened revoked listener: %v", err)
	}
}

func TestEngineRestartOnlyRebindsAStaleSocket(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, provider.EgressSocket)
	first, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := clearStaleSocket("unix", path); err == nil {
		t.Fatal("replaced a live listener")
	}
	first.Close()
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := clearStaleSocket("unix", path); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	replacement.Close()
	if after, err := os.Stat(dir); err != nil || !os.SameFile(before, after) {
		t.Fatal("replaced mounted directory")
	}
	if err := os.Symlink("other", filepath.Join(dir, provider.EgressSocket)); err != nil {
		t.Fatal(err)
	}
	if err := clearStaleSocket("unix", path); err == nil {
		t.Fatal("replaced a non-socket")
	}
}

func connect(t *testing.T, path, address, status string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", address, address)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 "+status+" ") {
		t.Fatalf("%s: %q %v", address, line, err)
	}
	if line, err = r.ReadString('\n'); line != "\r\n" || err != nil {
		t.Fatal("missing end of response")
	}
	return conn
}

func TestVibeAndAgyHaveIndependentActivationGatedExits(t *testing.T) {
	s, a := fixture(t)
	vibe, agy := a, a
	vibe.Provider = contract.ProviderVibe
	agy.Provider = contract.ProviderAgy
	echo := echoDial(t)
	var held atomic.Bool
	s.ActivationServes = func(_ context.Context, got private.Activation) (bool, error) {
		return got == agy || got == vibe && !held.Load(), nil
	}
	if _, err := s.acquireEgress(t.Context(), a, nil); err == nil {
		t.Fatal("PiG received an exit")
	}
	start := func(act private.Activation, want string) string {
		t.Helper()
		dir, err := egressDir(act)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		fixtureEgress(t, s, act)
		release, err := s.acquireEgress(t.Context(), act, func(_ context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || address != want {
				t.Errorf("wrong destination: %s %s", network, address)
				return nil, io.ErrClosedPipe
			}
			return echo()
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return filepath.Join(dir, provider.EgressSocket)
	}
	google := start(agy, "api.googleapis.com.:443")
	mistral := start(vibe, "api.mistral.ai.:443")
	for _, denied := range []string{"api.googleapis.com:443", "console.mistral.ai:443", "auth.mistral.ai:443", "api.mistral.ai.evil:443", "other.api.mistral.ai:443", "api.mistral.ai:80", "127.0.0.1:443"} {
		connect(t, mistral, denied, "403").Close()
	}
	connect(t, google, "api.mistral.ai:443", "403").Close()
	tunnel := connect(t, mistral, "Api.Mistral.Ai.:443", "200")
	held.Store(true)
	connect(t, mistral, "api.mistral.ai:443", "403").Close()
	s.Revoke(vibe)
	if _, err := tunnel.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("Vibe tunnel survived revocation: %v", err)
	}
	connect(t, google, "api.googleapis.com:443", "200").Close()
}

func TestDelayedLinkReadyCannotUndoRevocation(t *testing.T) {
	s, a := fixture(t)
	a.Provider = contract.ProviderVibe
	// Runtime loss can precede the store transition that closes the route.
	s.ActivationServes = func(context.Context, private.Activation) (bool, error) { return true, nil }
	echo := echoDial(t)
	dial := func(context.Context, string, string) (net.Conn, error) { return echo() }
	attach := func(act private.Activation) net.Conn {
		t.Helper()
		dir, err := egressDir(act)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		unit := fixtureEgress(t, s, act)
		release, err := s.acquireEgress(t.Context(), act, dial)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return connect(t, unit.socket, "api.mistral.ai:443", "200")
	}
	tunnel := attach(a)
	failure := filepath.Join(s.Layout.Data, "stop-fails")
	if err := os.WriteFile(failure, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(a); err == nil {
		t.Fatal("failed stop reported success")
	}
	if err := os.Remove(failure); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquireEgress(t.Context(), a, dial); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("late attachment after failed stop: %v", err)
	}
	if err := s.Revoke(a); err != nil {
		t.Fatal(err)
	}
	if _, err := tunnel.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("tunnel survived stop retry: %v", err)
	}
	older := a
	older.Generation--
	if err := s.Revoke(older); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquireEgress(t.Context(), a, dial); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("older retirement undid revocation: %v", err)
	}
	next := a
	next.Generation++
	attach(next).Close()
}
