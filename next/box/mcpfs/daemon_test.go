package mcpfs

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHealthTimesOutOnUnresponsiveDaemon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// The kernel accepts the connection but the daemon never replies.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := Health(ctx, path); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("health probe did not enforce its own timeout: err=%v caller=%v", err, ctx.Err())
	}
}

func TestBridgeRejectsUnmountedTree(t *testing.T) {
	dir := t.TempDir()
	b := &boxBridge{socketPath: filepath.Join(dir, SocketName), treeDir: filepath.Join(dir, "tree")}
	ln, err := net.Listen("unix", b.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Mkdir(b.treeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if !b.healthy(true) || b.healthy(false) {
		t.Fatal("a live socket and bare directory must not pass the mount check")
	}
}

func TestDaemonRegisterIsolatesScopesAndStreamsResources(t *testing.T) {
	dir, err := os.MkdirTemp("", "dyna-mcpfs-d-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	ctrl := filepath.Join(dir, "control.sock")
	sockets := filepath.Join(dir, "sockets")
	d := NewDaemon(DaemonConfig{
		ControlSocket: ctrl,
		SocketsDir:    sockets,
		SkipMount:     true,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- d.Serve(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ctrl); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}

	sockA, err := Register(ctx, ctrl, "box_a")
	if err != nil {
		t.Fatalf("register box_a: %v", err)
	}
	sockB, err := Register(ctx, ctrl, "box_b")
	if err != nil {
		t.Fatalf("register box_b: %v", err)
	}
	if sockA == sockB {
		t.Fatalf("scopes shared socket: %s", sockA)
	}

	clientA := NewBoxClient(sockA)
	clientB := NewBoxClient(sockB)

	if err := clientA.ReplaceCatalog(ctx, []Server{{
		Binding: "bind-a-1",
		Name:    "docs",
		Tools:   []Tool{{Name: "lookup", Description: "Look up docs"}},
		Resources: []Resource{
			{URI: "docs://guide.md", Name: "guide"},
			{URI: "docs://blocked.md", Name: "blocked"},
			{URI: "docs://hang.md", Name: "hang"},
		},
	}}); err != nil {
		t.Fatalf("box_a catalog: %v", err)
	}
	if err := clientB.ReplaceCatalog(ctx, []Server{{
		Binding: "bind-b-1",
		Name:    "other",
		Tools:   []Tool{{Name: "ping", Description: "Ping"}},
	}}); err != nil {
		t.Fatalf("box_b catalog: %v", err)
	}

	// Verify scope isolation: box_a only sees docs, box_b only sees other.
	d.FS().mu.RLock()
	aSnap := d.FS().scopes["box_a"].snapshot
	bSnap := d.FS().scopes["box_b"].snapshot
	d.FS().mu.RUnlock()
	if aSnap.root.children["docs"] == nil || aSnap.root.children["other"] != nil {
		t.Fatalf("box_a unexpected children: %v", aSnap.root.children)
	}
	if bSnap.root.children["other"] == nil || bSnap.root.children["docs"] != nil {
		t.Fatalf("box_b unexpected children: %v", bSnap.root.children)
	}

	canceled := make(chan struct{}, 1)
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	go func() {
		_ = clientA.ServeResourcesWithBinding(streamCtx, nil, func(ctx context.Context, server, binding, uri string) ([]byte, error) {
			switch uri {
			case "docs://guide.md":
				return []byte("hello from " + server + ":" + binding), nil
			case "docs://blocked.md":
				return nil, errors.New("resource forbidden\nsecond line\r\nthird line")
			case "docs://hang.md":
				<-ctx.Done()
				canceled <- struct{}{}
				return nil, ctx.Err()
			default:
				return nil, os.ErrNotExist
			}
		})
	}()

	// Check Health endpoint and verify repeated RegisterScope reuses healthy scope untouched!
	if err := Health(ctx, ctrl); err != nil {
		t.Fatalf("Health: %v", err)
	}
	sockAReuse, err := Register(ctx, ctrl, "box_a")
	if err != nil || sockAReuse != sockA {
		t.Fatalf("repeated Register box_a: sock=%q err=%v, want %q", sockAReuse, err, sockA)
	}

	// Wait for box_a resource bridge subscription to attach (and verify binding incarnation propagation).
	deadline = time.Now().Add(3 * time.Second)
	for {
		rc, err := d.readResource(ctx, "box_a", "docs", "bind-a-1", "docs://guide.md")
		if err == nil {
			data, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil || string(data) != "hello from docs:bind-a-1" {
				t.Fatalf("read guide: data=%q err=%v", data, rerr)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("read guide never succeeded: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Refused multiline resource error returns promptly without tripping net/http header validation.
	if _, err := d.readResource(ctx, "box_a", "docs", "bind-a-1", "docs://blocked.md"); err == nil || !strings.Contains(err.Error(), "resource forbidden") {
		t.Fatalf("blocked multiline resource err = %v, want resource forbidden", err)
	}

	// Context cancellation propagates promptly to box_a's upstream reader and leaves pending map empty.
	for range 10 {
		hangCtx, cancelHang := context.WithTimeout(ctx, 40*time.Millisecond)
		_, err := d.readResource(hangCtx, "box_a", "docs", "bind-a-1", "docs://hang.md")
		cancelHang()
		if err == nil {
			t.Fatal("hang resource should fail on timeout")
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream resource reader did not receive cancellation")
		}
		d.mu.Lock()
		b := d.boxes["box_a"]
		d.mu.Unlock()
		b.mu.Lock()
		remaining := len(b.pending)
		b.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("pending reads leaked after timeout cancellation: %d", remaining)
		}
	}

	// Unregister while an active read is in flight drains cleanly without deadlocking lifecycleMu/mu!
	inFlightDone := make(chan error, 1)
	go func() {
		_, err := d.readResource(ctx, "box_a", "docs", "bind-a-1", "docs://hang.md")
		inFlightDone <- err
	}()
	time.Sleep(30 * time.Millisecond)
	if err := Unregister(ctx, ctrl, "box_a"); err != nil {
		t.Fatalf("unregister box_a: %v", err)
	}
	select {
	case err := <-inFlightDone:
		if err == nil {
			t.Fatal("in-flight read should fail on unregister")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight read deadlocked during UnregisterScope")
	}
	if _, err := os.Stat(sockA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unregistered socket still exists: %v", err)
	}
	if _, err := d.readResource(ctx, "box_a", "docs", "bind-a-1", "docs://guide.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unregistered scope read err = %v, want os.ErrNotExist", err)
	}

	cancel()
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

// Closing a finished read cancels it in the box, which must not lose the answer to the next read.
func TestClosingAReadKeepsTheNextAnswer(t *testing.T) {
	dir, err := os.MkdirTemp("", "dyna-mcpfs-c-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctrl := filepath.Join(dir, "control.sock")
	d := NewDaemon(DaemonConfig{ControlSocket: ctrl, SocketsDir: filepath.Join(dir, "sockets"), SkipMount: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = d.Serve(ctx) }()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ctrl); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control socket did not appear")
		}
	}
	sock, err := Register(ctx, ctrl, "box_a")
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{})
	go func() {
		_ = NewBoxClient(sock).ServeResourcesWithBinding(ctx, func() { close(connected) }, func(_ context.Context, _, _, uri string) ([]byte, error) {
			switch uri {
			case "docs://refused.md":
				return nil, errors.New("refused")
			case "docs://long.md":
				return make([]byte, 1<<20), nil
			}
			return []byte("hello"), nil
		})
	}()
	<-connected
	// The loss is a race, so it takes many rounds to show.
	for round := range 10000 {
		uris := []string{"docs://guide.md", "docs://refused.md"}
		if round%100 == 0 {
			uris = append(uris, "docs://long.md")
		}
		for _, uri := range uris {
			readCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			rc, err := d.readResource(readCtx, "box_a", "docs", "bind", uri)
			if refused := uri == "docs://refused.md"; refused != (err != nil) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("round %d: read %s: %v", round, uri, err)
			}
			if err == nil {
				// The long one is closed before its end.
				if _, err := io.ReadAll(io.LimitReader(rc, 64)); err != nil {
					t.Fatalf("round %d: read %s: %v", round, uri, err)
				}
				_ = rc.Close()
			}
			stop()
		}
	}
}
