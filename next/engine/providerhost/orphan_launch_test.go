package providerhost

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Kill the engine while its scoped Podman process is alive but hasn't created
// anything. The next engine must not mistake an empty name for a finished stop.
func TestRestartWhileLaunchPending(t *testing.T) {
	if root := os.Getenv("FIXTURE_LAUNCHER"); root != "" {
		s, a := fixtureSupervisor(root, os.Getenv("TEST_BINARY"))
		t.Fatal("launch returned before engine death", s.Start(t.Context(), a))
	}
	s, a := fixture(t)
	fifo := func(name string) *os.File {
		t.Helper()
		path := filepath.Join(s.Layout.Data, name)
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	ready, resume := fifo("ready"), fifo("resume")
	child := exec.CommandContext(t.Context(), s.Binary, "-test.run=^TestRestartWhileLaunchPending$")
	child.Env = append(os.Environ(), "FIXTURE_LAUNCHER="+s.Layout.Data)
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if err := ready.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
		t.Fatalf("launcher not ready: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	scratch := filepath.Join(s.Layout.ProviderScratch(), identity(a))
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal(err)
	}
	before := logCalls(t)
	stopErr := s.Stop(t.Context(), a)
	after := logCalls(t)
	if _, err := resume.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	if stopErr == nil || before != after {
		t.Fatalf("checked absence before the launcher exited: %v, %s", stopErr, strings.TrimPrefix(after, before))
	}
	// The orphan can't be joined by the new engine. Wait for its final close.
	path := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "dyna-provider-start.lock")
	if err := exec.CommandContext(t.Context(), "flock", "-w", "10", path, "true").Run(); err != nil {
		t.Fatalf("launch fence not released: %v", err)
	}
	id, _, err := lookup(t.Context(), a)
	if err != nil || id == "" {
		t.Fatalf("orphan didn't launch: %q, %v", id, err)
	}
	next := a
	next.Generation++
	if err := s.Stop(t.Context(), next); !errors.Is(err, ErrRuntimeLost) || strings.Contains(logCalls(t), "rm --force") {
		t.Fatalf("wrong generation could remove orphan: %v", err)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal("removed scratch before confirming launch ownership", err)
	}
	if err := s.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatal("orphan scratch survived confirmed stop", err)
	}
	if err := s.Start(t.Context(), next); err != nil {
		t.Fatalf("next generation: %v", err)
	}
}
