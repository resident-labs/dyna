package podman

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInspectAgyLockLifetime(t *testing.T) {
	// Adopt and reap the fixture that outlives timeout without changing the
	// child handling of any other test in this package.
	const reaper = "DYNA_TEST_AGY_LOCK_REAPER"
	if os.Getenv(reaper) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestInspectAgyLockLifetime$")
		cmd.Env = append(os.Environ(), reaper+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v\n%s", err, out)
		}
		return
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Setenv("ROOT", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	entered, resume := newScriptSignal(t), newScriptSignal(t)
	t.Setenv("ENTERED", entered.path)
	t.Setenv("RESUME", resume.path)
	// Flock itself needs its target, never any earlier grant. No inspection
	// command should inherit even one descriptor from either namespace.
	const checkFDs = `#!/bin/bash
set -eu
for fd in /proc/$$/fd/*; do
 if [[ $0 == */flock && ${fd##*/} == "$2" ]]; then continue; fi
 for file in "$ROOT"/locks/*.{lock,rotate}; do
  [[ ! $fd -ef $file ]] || exit 99
 done
done
`
	write(t, root+"/flock", checkFDs+`exec /usr/bin/flock "$@"`, 0700)
	write(t, root+"/pgrep", checkFDs+`exit 1`, 0700)
	write(t, root+"/podman", checkFDs+`case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'ps -aq') printf '%064d\n' 5;;
 'pod ps') ;;
 'volume ls') if [[ $6 != label=dyna.stack ]]; then printf 'dyna-box-box_%s\n' A B; fi;;
 'volume inspect') [[ $MODE != early ]] || exit 125;;
 'unshare perl') if [[ $3 == -e ]]; then shift; exec "$@"; fi; cat >/dev/null; printf '1:2\n1:3\n';;
 'container inspect') printf '{"Mounts":[{"Type":"bind","Source":"%s/other"}]}\n' "$ROOT";;
 *) exit 125;;
esac`, 0700)
	write(t, root+"/realpath", checkFDs+`if [[ $1 == -m && $MODE == slow ]]; then
 trap '' TERM
 echo ready > "$ENTERED"
 read -r -t 10 < "$RESUME"
 echo resumed > "$ENTERED"
 exit 0
fi
exec /usr/bin/realpath "$@"`, 0700)
	var locks []*os.File
	for _, box := range []string{"box_A", "box_B"} {
		write(t, root+"/volumes/dyna-box-"+box+"/_data/file", "", 0600)
		base := root + "/locks/box-" + box
		write(t, base+".epoch", "1\n", 0600)
		for _, ext := range []string{".lock", ".rotate"} {
			write(t, base+ext, "", 0600)
			f, err := os.Open(base + ext)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			locks = append(locks, f)
		}
	}
	checkLocks := func(busy bool) {
		t.Helper()
		for _, f := range locks {
			err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if busy && errors.Is(err, unix.EWOULDBLOCK) {
				continue
			}
			if busy || err != nil {
				t.Fatalf("%s: exclusive lock: %v, want busy=%t", f.Name(), err, busy)
			}
			if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("MODE", "early")
	refuse := func(want int) {
		t.Helper()
		_, err := shell(t, nil, agyRetainedScript, root, "held", root+"/share/rooms")
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != want {
			t.Fatalf("got %v, want %d", err, want)
		}
	}
	refuse(84)
	checkLocks(false)
	t.Setenv("MODE", "slow")
	// The frame completes when the pipeline dies on TERM, even though a
	// blocked mount helper is still alive. Hold it there until after reprobe.
	cmd := exec.Command("bash", "-c", frameScript, "dyna-frame", "timeout", "-k", "1s", "1s", "bash", "-c", agyRetainedScript, "dyna-agy-retained", root, "held", root+"/share/rooms")
	cmd.Stdin = bytes.NewBufferString("DYNA-IN 00000000000000000000\n")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
		for {
			_, err := unix.Wait4(-1, nil, 0, nil)
			if err == unix.ECHILD {
				break
			}
			if err != nil && err != unix.EINTR {
				t.Fatal(err)
			}
		}
	}()
	defer func() {
		resume.write(t, "done")
		if !t.Failed() && entered.read(t) != "resumed" {
			t.Fatal("mount helper did not survive the timeout")
		}
	}()
	if entered.read(t) != "ready" {
		t.Fatal("mount check did not start")
	}
	checkLocks(true)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	body, status, err := parseReply(out.Bytes())
	if err != nil || status != 124 || !bytes.HasSuffix(body, []byte("\x00DYNA-AGY:61\x00")) {
		t.Fatalf("timeout status %d: %v, %q", status, err, body)
	}
	checkLocks(false)
	// Fresh proof must still refuse a real writer, including one on the
	// last descriptor after the other three have already been acquired.
	last := int(locks[len(locks)-1].Fd())
	if err := unix.Flock(last, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	refuse(73)
	if err := unix.Flock(last, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	checkLocks(false)
	t.Setenv("MODE", "clean")
	if out, err := shell(t, nil, agyRetainedScript, root, "held", root+"/share/rooms"); err != nil || !bytes.HasSuffix(out, []byte("complete held\n")) {
		t.Fatalf("fresh inspection: %v, %q", err, out)
	}
	checkLocks(false)
}
