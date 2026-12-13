package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestLoopbackForwardsOnlyToMountedSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- relay(ctx, local, path) }()
	open := func() net.Conn {
		c, err := net.DialTimeout("tcp", local.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		return c
	}
	// No engine listener during restart. An attempted connection ends at once;
	// no direct route, no retry after the engine returns.
	var buf [4]byte
	if _, err := open().Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("missing mount: %v", err)
	}
	socket, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	for range 2 {
		client := open()
		server, err := socket.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		server.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(client, "ping"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(server, buf[:]); err != nil || string(buf[:]) != "ping" {
			t.Fatalf("server: %q %v", buf, err)
		}
		if _, err := io.WriteString(server, "pong"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(client, buf[:]); err != nil || string(buf[:]) != "pong" {
			t.Fatalf("client: %q %v", buf, err)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := relay(t.Context(), local, path); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dead listener failure: %v", err)
	}
}
