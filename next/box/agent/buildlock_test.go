package agent

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func installBuildShims(t *testing.T, tools map[string]string) *buildLock {
	t.Helper()
	folder := t.TempDir()
	for name, script := range tools {
		writeFile(t, filepath.Join(folder, name), "#!/bin/bash\n"+script+"\n")
	}
	t.Setenv("PATH", folder+":"+os.Getenv("PATH"))
	t.Setenv("CARGO_TARGET_DIR", t.TempDir())
	// A test run by a box's own build, as a workflow agent's go test is, holds that box's lock and says so to its children; these
	// shims would then never queue.
	t.Setenv("DYNA_BUILD_LOCK", "")
	shims := t.TempDir()
	lock, err := newBuildLock(shims, buildLockHold)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.listener.Close() })
	t.Setenv("PATH", shims+":"+os.Getenv("PATH"))
	return lock
}

func inShell(t *testing.T, ctx context.Context, command string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.WaitDelay = 100 * time.Millisecond // a shim killed in the queue may leave a child on the pipe
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestBuildsTakeTurnsAndReadsDoNotWait(t *testing.T) {
	marks := t.TempDir()
	lock := installBuildShims(t, map[string]string{
		"make":  `mkdir "` + marks + `/building" || { echo overlap; exit 9; }; sleep 0.3; rmdir "` + marks + `/building"`,
		"go":    `echo "real go: $*"`,
		"cargo": `echo "real cargo: $*"`,
		"npm":   `echo "real npm: $*"`,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	release, err := lock.acquire(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	var builds sync.WaitGroup
	t.Cleanup(func() { cancel(); release(); builds.Wait() })
	for range 3 {
		builds.Go(func() {
			if out, err := inShell(t, ctx, "make"); err != nil {
				t.Errorf("make: %v: %s", err, out)
			}
		})
	}
	for _, read := range []string{"go version", "go env GOPATH", "cargo metadata", "npm ls", "npm --version", "cargo --version", "grep -c . /dev/null || true", "git --version"} {
		started := time.Now()
		out, err := inShell(t, ctx, read)
		if err != nil || time.Since(started) > 2*time.Second {
			t.Fatalf("%q held for %s: %v: %s", read, time.Since(started), err, out)
		}
	}
	release()
	builds.Wait()
	if _, err := os.Stat(filepath.Join(marks, "building")); !os.IsNotExist(err) {
		t.Fatal("a build was left in the middle")
	}
}

func TestAShimPassesThroughAndABuildFindsTheRealTools(t *testing.T) {
	lock := installBuildShims(t, map[string]string{
		"go":   `echo "go $*"; exit 7`,
		"make": `go test ./...; echo "inner exit $?"; [ "$1" != quiet ] || exit 5`,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// A build runs inside the lock, so a tool it calls must not queue behind it. This would hang otherwise.
	if out, err := inShell(t, ctx, "make"); err != nil || out != "go test ./...\ninner exit 7\n" {
		t.Fatalf("%q: %v", out, err)
	}
	if out, err := inShell(t, ctx, "make quiet >/dev/null"); err == nil || !strings.Contains(err.Error(), "exit status 5") {
		t.Fatalf("%q: %v", out, err)
	}
	if out, err := inShell(t, ctx, "go build ./... || echo code $?"); err != nil || !strings.Contains(out, "code 7") {
		t.Fatalf("%q: %v", out, err)
	}
	// exec() holds the lock itself, so what it runs must not queue behind it either.
	release, err := lock.acquire(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, reason := runCommand(ctx, t.TempDir(), []string{"make"}, commandOpts{}, 5*time.Second); reason != "" || got.Stdout != "go test ./...\ninner exit 7\n" {
		t.Fatalf("nested tools: %+v %s", got, reason)
	}
	// A wrapper the shim passes keeps the shims for what it runs, so its builds still queue.
	waiting, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	if out, err := inShell(t, waiting, "go version; make"); err == nil {
		t.Fatalf("a build ran past the lock: %q", out)
	}
}

// Real cargo gives every worktree's crate one name in a shared target and judges it by file times, so a tree whose files are
// older than the last build would get that build's binary. This cargo keeps that rule.
func TestEachTreeBuildsItsOwnCodeInASharedTarget(t *testing.T) {
	lock := installBuildShims(t, map[string]string{"cargo": `
source=$(git rev-parse --show-toplevel)/code
if [ "$source" -nt "$CARGO_TARGET_DIR/binary" ]; then cp "$source" "$CARGO_TARGET_DIR/binary"; fi
cat "$CARGO_TARGET_DIR/binary"`})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tree := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "init", "-q")
		writeFile(t, filepath.Join(dir, "code"), name)
		gitIn(t, dir, "add", "-A")
		return dir
	}
	one, two := tree("one"), tree("two")
	time.Sleep(20 * time.Millisecond) // Both trees' files are now older than anything built from here on.
	build := func(dir string) string {
		t.Helper()
		out, err := inShell(t, ctx, "cd "+dir+" && cargo build")
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return out
	}
	for i, step := range [][2]string{{one, "one"}, {two, "two"}, {two, "two"}, {one, "one"}} {
		if got := build(step[0]); got != step[1] {
			t.Fatalf("build %d in %s gave %q", i, step[1], got)
		}
	}
	release, err := lock.acquire(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, reason := runCommand(ctx, two, []string{"cargo", "build"}, commandOpts{}, 5*time.Second); reason != "" || got.Stdout != "two" {
		t.Fatalf("cargo under exec lock: %+v %s", got, reason)
	}
}

func TestAWaitingBuildSaysSo(t *testing.T) {
	lock := installBuildShims(t, map[string]string{"make": `echo built`})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	release, err := lock.acquire(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, release)
	out, err := inShell(t, ctx, "make")
	if err != nil || !strings.Contains(out, "waiting for the box's build lock") || !strings.Contains(out, "built") {
		t.Fatalf("%q: %v", out, err)
	}
}

func TestABuildThatNeverEndsLetsTheNextOneGo(t *testing.T) {
	lock, err := newBuildLock(t.TempDir(), 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.listener.Close()
	ask := func() *bufio.Reader {
		conn, err := net.Dial("tcp", lock.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		return bufio.NewReader(conn)
	}
	if line, err := ask().ReadString('\n'); err != nil || line != "go\n" {
		t.Fatalf("%q: %v", line, err)
	}
	// The first holder never hangs up. The next one waits out the limit and goes.
	next := ask()
	for _, want := range []string{"wait\n", "go\n"} {
		if line, err := next.ReadString('\n'); err != nil || line != want {
			t.Fatalf("%q, want %q: %v", line, want, err)
		}
	}
}
