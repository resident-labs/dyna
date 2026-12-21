package provider

import (
	"context"
	"errors"

	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestIdleWorkerRequiresDisconnectedSettledStateAndCleanShutdown(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		socket := filepath.Join(t.TempDir(), "w")
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		connected := make(chan struct{})
		check := make(chan struct{}, 1)
		var settled atomic.Bool
		done := make(chan error, 1)
		go func() {
			done <- serveWorker(ctx, listener, func(ctx context.Context, client *http.Client) error {
				SetIdleCheck(ctx, 50*time.Millisecond, func() bool {
					select {
					case check <- struct{}{}:
					default:
					}
					return settled.Load()
				})
				req, _ := http.NewRequestWithContext(ctx, "POST", "http://dyna/test", nil)
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				resp.Body.Close()
				close(connected)
				<-ctx.Done()
				if refuse {
					return errors.New("adapter not joined")
				}
				return nil
			})
		}()
		c, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		go ServeLink(ctx, c, http.NotFoundHandler())
		select {
		case <-connected:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case <-check:
			t.Fatal("checked for parking while connected")
		default:
		}
		c.Close()
		select {
		case <-check:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case <-done:
			t.Fatal("parked while unsettled")
		default:
		}
		settled.Store(true)
		select {
		case err := <-done:
			if err == nil || errors.Is(err, ErrParked) == refuse {
				t.Fatalf("refuse=%v: %v", refuse, err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
	}
}

func TestOnlyParkedWorkerReusesItsExactHome(t *testing.T) {
	// The process signals an explicit clean park, then requires its original file
	// and a resume indication. A fresh process may never invent a replacement.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "fake-worker")
	const fixture = `#!/bin/sh
set -eu
if [ "${DYNA_RESUME:-}" = 1 ]; then
 [ "$(cat "$HOME/native")" = settled ] || exit 1
 echo resumed > "$HOME/native"
else
 echo settled > "$HOME/native"
fi
exit 78
`
	if err := os.WriteFile(binary, []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	m := manager{cgroup: testCgroup(t), ctx: ctx, scratch: testScratch(t), binary: binary, slots: make(chan struct{}, 2), workers: make(map[string]*worker)}
	if m.attach("late", true, false) != ConversationLost || m.attach("late", false, false) != ConversationLost {
		t.Fatal("strict reconnect allowed an unproven worker")
	}
	path := m.attach("first", false, false)
	w := m.workers["first"]
	if w == nil {
		t.Fatal("no worker")
	}
	<-w.done
	if !w.parked || !w.clean {
		t.Fatal("clean parking failed")
	}
	if got := m.attach("first", true, false); got != path {
		t.Fatalf("wrong home %q != %q", got, path)
	}
	resumed := m.workers["first"]
	<-resumed.done
	if resumed == w || !resumed.parked {
		t.Fatal("worker did not resume")
	}
	data, err := os.ReadFile(filepath.Join(w.home, "native"))
	if err != nil || string(data) != "resumed\n" {
		t.Fatal("lost native state")
	}
	m.expire(time.Now())
	if m.workers["first"] != resumed {
		t.Fatal("removed unexpired parked state")
	}
	m.expire(time.Now().Add(25 * time.Hour))
	if m.workers["first"] != nil || m.attach("first", true, false) != ConversationLost {
		t.Fatal("reopened expired generation")
	}
	if !m.retire("first") || m.attach("first", true, false) != ConversationLost {
		t.Fatal("retired state reopened")
	}
	if _, err := os.Stat(w.home); !os.IsNotExist(err) {
		t.Fatal("retired HOME remains")
	}
}

func TestIgnoredRootlessLimitsPreventReadiness(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	limits := map[string]string{"cpu.max": "400000 100000\n", "memory.max": "4294967296\n", "memory.swap.max": "0\n", "pids.max": "1024\n"}
	for name, value := range limits {
		write(name, value)
	}
	if err := checkLimits(dir, Standard); err != nil {
		t.Fatal(err)
	}
	if err := checkLimits(dir, PiG); err == nil {
		t.Fatal("unscaled cgroup accepted for a PiG reservation")
	}
	for name, value := range limits {
		write(name, "max\n")
		if err := checkLimits(dir, Standard); err == nil {
			t.Errorf("missing %s accepted", name)
		}
		write(name, value)
	}
	write("memory.max", "8589934592")
	write("pids.max", "2048")
	if err := checkLimits(dir, Agy); err != nil {
		t.Fatalf("Antigravity provider capacity: %v", err)
	}
	if err := checkLimits(dir, Standard); err == nil {
		t.Fatal("Antigravity limits accepted for a Vibe reservation")
	}
	write("memory.max", "2147483648\n")
	write("cpu.max", "200000 100000\n")
	write("pids.max", "1025\n")
	if err := checkLimits(dir, PiG); err == nil {
		t.Fatal("excess PiG task limit accepted")
	}
	write("pids.max", "1024\n")
	if err := checkLimits(dir, PiG); err != nil {
		t.Fatalf("PiG provider capacity: %v", err)
	}
	if err := checkLimits(dir, WorkerSmoke); err == nil {
		t.Fatal("unscaled cgroup accepted for the synthetic worker")
	}
	write("memory.max", "1073741824")
	write("cpu.max", "100000 100000")
	write("pids.max", "256")
	if err := checkLimits(dir, WorkerSmoke); err != nil {
		t.Fatalf("worker smoke capacity: %v", err)
	}
}

// Vibe 3.2.0 populates plugin checkouts and then seals their directories
// to 0500. A successful CLI join must still let us erase the worker's HOME.
func TestReadOnlyWorkerHome(t *testing.T) {
	for _, tc := range []struct{ name, exit string }{
		{"exit", "0"}, {"retire park", "78"}, {"expire park", "78"}, {"crash", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			target := filepath.Join(dir, "outside")
			if err := os.Mkdir(target, 0500); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(dir, "worker")
			const fixture = `#!/bin/sh
set -eu
mkdir -p "$HOME/plugins/skills"
echo content > "$HOME/plugins/skills/SKILL.md"
ln -s "${0%/*}/outside" "$HOME/plugins/skills/link"
chmod 500 "$HOME/plugins/skills" "$HOME/plugins"
exit `
			if err := os.WriteFile(binary, []byte(fixture+tc.exit+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			m := manager{cgroup: testCgroup(t), ctx: ctx, scratch: testScratch(t), binary: binary, slots: make(chan struct{}, 1), workers: make(map[string]*worker)}
			m.attach("key", false, false)
			w := m.workers["key"]
			if w == nil {
				t.Fatal("worker did not start")
			}
			<-w.done
			defer func() {
				os.Chmod(filepath.Join(w.home, "plugins"), 0700)
				os.Chmod(filepath.Join(w.home, "plugins/skills"), 0700)
				os.RemoveAll(w.home)
			}()
			if tc.exit != "0" {
				if info, err := os.Stat(filepath.Join(w.home, "plugins/skills")); err != nil || info.Mode().Perm() != 0500 {
					t.Fatal("changed a parked or unjoined HOME")
				}
			}
			if tc.name == "expire park" {
				m.expire(time.Now().Add(25 * time.Hour))
			} else if !m.retire("key") {
				t.Fatalf("retirement refused, clean=%v parked=%v", w.clean, w.parked)
			}
			if _, err := os.Stat(w.home); !os.IsNotExist(err) || m.attach("key", true, false) != ConversationLost {
				t.Fatal("worker HOME not erased and tombstoned")
			}
			if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0500 {
				t.Fatal("followed a symlink outside HOME")
			}
		})
	}
}

func TestRetirementSucceedsWhenHomeRemovalFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	w := &worker{home: filepath.Join(file, "home"), clean: true, parked: true, cancel: func() {}, done: make(chan struct{})}
	close(w.done)
	m := manager{workers: map[string]*worker{"key": w}}
	m.expire(time.Now())
	if !m.retire("key") || m.attach("key", true, false) != ConversationLost {
		t.Fatal("a HOME that could not be erased held the retirement")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(w.home, 0700); err != nil {
		t.Fatal(err)
	}
	m.expire(time.Now())
	if _, err := os.Stat(w.home); !os.IsNotExist(err) || m.workers["key"] != nil {
		t.Fatal("retired HOME was not cleaned up on retry")
	}
}
