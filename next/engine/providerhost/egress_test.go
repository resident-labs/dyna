package providerhost

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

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
	path := filepath.Join(dir, provider.EgressSocket)
	other := a
	other.Generation++
	var gate, attempts atomic.Int32
	dial := func(_ context.Context, network, address string) (net.Conn, error) {
		attempts.Add(1)
		if network != "tcp" || address != "api.googleapis.com.:443" {
			t.Errorf("unexpected destination: %s %s", network, address)
			return nil, io.ErrClosedPipe
		}
		near, far := net.Pipe()
		go func() { defer far.Close(); _, _ = io.Copy(far, far) }()
		return near, nil
	}
	if _, err := s.acquireEgress(a, dial); err == nil {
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
		release, err := s.acquireEgress(a, dial)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	t.Cleanup(func() { s.Revoke(a) })
	first, second := acquire(), acquire()
	if _, err := s.acquireEgress(other, dial); !errors.Is(err, ErrRuntimeLost) {
		t.Fatal("activation shared a foreign exit")
	}
	first()
	s.Revoke(other)
	connect := func(address, status string) net.Conn {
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
	for _, dest := range []string{"google.com.evil.invalid:443", "notgoogle.com:443", "bad..google.com:443", "127.0.0.1:443", "api.googleapis.com:80"} {
		connect(dest, "403").Close()
	}
	const allowed = "Api.Googleapis.Com.:443"
	tunnel := connect(allowed, "200")
	if _, err := io.WriteString(tunnel, "ping"); err != nil {
		t.Fatal(err)
	}
	var got [4]byte
	if _, err := io.ReadFull(tunnel, got[:]); err != nil || string(got[:]) != "ping" {
		t.Fatalf("echo %q: %v", got, err)
	}
	gate.Store(1)
	connect(allowed, "403").Close()
	gate.Store(2)
	connect(allowed, "403").Close()
	if attempts.Load() != 1 {
		t.Fatalf("%d dials", attempts.Load())
	}
	// Even an incomplete request and an established tunnel must be joined.
	idle, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	s.Revoke(a)
	if _, err := tunnel.Read(got[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("tunnel survived revocation: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("listener survived revocation")
	}
	release := acquire()
	second() // A stale release must not cancel a replacement listener.
	connect(allowed, "403").Close()
	release()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("last link release did not revoke")
	}
}

func TestEngineRestartOnlyRebindsAStaleSocket(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	first, err := listenEgress(dir)
	if err != nil {
		t.Fatal(err)
	}
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if _, err := listenEgress(dir); err == nil {
		t.Fatal("replaced a live listener")
	}
	first.Close()
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := listenEgress(dir)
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
	if _, err := listenEgress(dir); err == nil {
		t.Fatal("replaced a non-socket")
	}
}
