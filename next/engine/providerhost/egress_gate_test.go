package providerhost

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/egress"
)

func testGate(t *testing.T, dial egress.Dial) (string, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gate")
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Net: "unixpacket", Name: path})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveGate(ctx, l, dial)
	}()
	stop := func() {
		t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("gate did not join")
		}
	}
	t.Cleanup(stop)
	return path, stop
}

func TestEgressGateHandsOffConnectedTCP(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	path, stop := testGate(t, func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "api.example:443" {
			t.Errorf("wrong request: %s %s", network, address)
			return nil, egress.ErrRefused
		}
		return new(net.Dialer).DialContext(ctx, network, upstream.Addr().String())
	})
	client, err := gateDial(path)(t.Context(), "tcp", "api.example:443")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := upstream.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	stop() // Closing the gate must not close a tunnel already handed off.
	for _, c := range []net.Conn{client, peer} {
		c.SetDeadline(time.Now().Add(3 * time.Second))
	}
	if _, err := io.WriteString(peer, "ping"); err != nil {
		t.Fatal(err)
	}
	var got [4]byte
	if _, err := io.ReadFull(client, got[:]); err != nil || string(got[:]) != "ping" {
		t.Fatalf("upstream data: %q %v", got, err)
	}
	if _, err := io.WriteString(client, "pong"); err != nil {
		t.Fatal(err)
	}
	client.Close() // EOF proves neither process retained a descriptor.
	if got, err := io.ReadAll(peer); err != nil || string(got) != "pong" {
		t.Fatalf("downstream data and EOF: %q %v", got, err)
	}
}

func TestEgressGateRefusesBadRequestsAndNeverReplays(t *testing.T) {
	var calls atomic.Int32
	path, _ := testGate(t, func(_ context.Context, _, address string) (net.Conn, error) {
		calls.Add(1)
		if address == "broken.example:443" {
			return nil, io.ErrClosedPipe // connection lost without a decision
		}
		return nil, egress.ErrRefused
	})
	dial := gateDial(path)
	for _, address := range []string{"example:80", "example", ":443", strings.Repeat("x", 508) + ":443extra"} {
		if _, err := dial(t.Context(), "tcp", address); !errors.Is(err, egress.ErrRefused) {
			t.Fatalf("%q: %v", address, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("malformed request reached public dial")
	}
	if _, err := dial(t.Context(), "tcp", "denied.example:443"); !errors.Is(err, egress.ErrRefused) {
		t.Fatal(err)
	}
	if _, err := dial(t.Context(), "tcp", "broken.example:443"); !errors.Is(err, io.EOF) {
		t.Fatalf("ambiguous result: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d dials for two requests", n)
	}
}

func TestEgressGateJoinsPendingRequests(t *testing.T) {
	for _, side := range []string{"helper", "engine"} {
		t.Run(side, func(t *testing.T) {
			started, ended := make(chan struct{}), make(chan struct{})
			path, stop := testGate(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(started)
				<-ctx.Done()
				close(ended)
				return nil, ctx.Err()
			})
			idle, err := net.Dial("unixpacket", path)
			if err != nil {
				t.Fatal(err)
			}
			defer idle.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := gateDial(path)(ctx, "tcp", "example:443")
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("no dial")
			}
			if side == "helper" {
				cancel()
			} else {
				stop()
			}
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("dial not canceled")
			}
			if err := <-result; err == nil || side == "helper" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation: %v", err)
			}
		})
	}
}

func TestEgressGateWaitIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := gateDial(path)(t.Context(), "tcp", "example:443")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
			t.Fatalf("absent gate: %v after %v", err, time.Since(start))
		}
	})
}

func TestEgressGateWaitsForRebind(t *testing.T) {
	// A crashed engine leaves a socket inode but no listener. Bring the new
	// gate into place between attempts without depending on wall time.
	live, _ := testGate(t, func(context.Context, string, string) (net.Conn, error) { return nil, egress.ErrRefused })
	path := live + ".stale"
	stale, err := net.ListenUnix("unixpacket", &net.UnixAddr{Net: "unixpacket", Name: path})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	synctest.Test(t, func(t *testing.T) {
		time.AfterFunc(time.Millisecond, func() {
			if err := os.Rename(live, path); err != nil {
				t.Error(err)
			}
		})
		if _, err := gateDial(path)(t.Context(), "tcp", "example:443"); !errors.Is(err, egress.ErrRefused) {
			t.Fatalf("didn't reach replacement gate: %v", err)
		}
	})
}

func TestEgressGateClosesMalformedRights(t *testing.T) {
	for _, test := range []struct {
		status string
		count  int
	}{{"+", 0}, {"+", 1}, {"-", 1}, {"++", 1}, {"+", 2}, {"+", 8}} {
		// A pipe instead of a TCP socket is invalid even in a well-formed
		// message. It also lets us observe leaks without counting unrelated FDs.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		fds := make([]int, test.count)
		for i := range fds {
			fds[i] = int(w.Fd())
		}
		addr := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "fake"), Net: "unixpacket"}
		l, err := net.ListenUnix(addr.Net, addr)
		if err != nil {
			t.Fatal(err)
		}
		client, err := net.DialUnix(addr.Net, nil, addr)
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		l.Close()
		if _, _, err := server.WriteMsgUnix([]byte(test.status), syscall.UnixRights(fds...), nil); err != nil {
			t.Fatal(err)
		}
		server.Close()
		w.Close()
		if _, err := receiveGrant(t.Context(), client); err == nil {
			t.Fatalf("accepted %+v", test)
		}
		client.Close()
		r.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := r.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("descriptor leaked for %+v: %v", test, err)
		}
	}
}
