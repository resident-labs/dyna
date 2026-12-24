package provider

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A container's processes own its files. A symlink they plant must not lead the engine to another socket, in there or on the host.
func TestDialFollowsNoLinkInTheContainer(t *testing.T) {
	outside, err := os.MkdirTemp("", "dial-") // unix sockets have a fixed path budget
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(outside)
	root := filepath.Join(outside, "root")
	if err := os.MkdirAll(filepath.Join(root, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"host", "root/real/socket"} {
		listener, err := net.Listen("unix", filepath.Join(outside, path))
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
	}
	for link, target := range map[string]string{"up": "../host", "host": filepath.Join(outside, "host"), "socket": "real/socket", "dir": "real", "self": "/proc/self/root" + filepath.Join(outside, "host")} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, reachable := range map[string]bool{
		"/real/socket": true, "/up": false, "/host": false, "/socket": false, "/dir/socket": false, "/self": false, "/../host": false, "/missing": false,
	} {
		conn, err := Dial(t.Context(), root, path)
		if (err == nil) != reachable {
			t.Errorf("%s: %v", path, err)
		}
		if err == nil {
			conn.Close()
		}
	}
}

func TestProbeWaitsForARuntimeThatStartsButNotForOneThatExited(t *testing.T) {
	root, err := os.MkdirTemp("", "probe-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cgroup, storage := testCgroup(t), testScratch(t)
	time.AfterFunc(200*time.Millisecond, func() {
		done <- supervise(ctx, filepath.Join(root, Control), "/missing", "pig", cgroup, storage, "")
	})
	boot, err := Probe(t.Context(), root)
	if err != nil || len(boot) < 16 {
		t.Fatalf("starting runtime: %q %v", boot, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := Probe(t.Context(), root); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("exited runtime after %s: %v", time.Since(start), err)
	}
}
