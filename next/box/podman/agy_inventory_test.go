package podman

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/resident-labs/dyna/box"
)

func TestAgyInventoryIsReadOnlyAndFailsClosed(t *testing.T) {
	for _, scenario := range []string{"clean", "compose", "wrong owner", "compose state", "missing epoch", "busy", "process", "stopped mount", "orphan", "changed", "broken link", "linked state", "private state", "probe failure"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			write(t, root+"/pgrep", "#!/bin/bash\n[[ $SCENARIO == process ]]\n", 0700)
			write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'ps -aq') echo container;;
 'container inspect') if [[ $SCENARIO == 'stopped mount' ]]; then echo /opt/agy/account; else echo /box; fi;;
 'volume ls')
  [[ $SCENARIO != 'probe failure' ]] || exit 125
  echo dyna-box-box_1
  if [[ -d $ROOT/volumes/dyna-box-box_1-db_cache-1 ]]; then echo dyna-box-box_1-db_cache-1; fi
  if [[ $SCENARIO == changed && -e $ROOT/inspected ]]; then echo dyna-box-box_2; fi;;
 'volume inspect')
  touch "$ROOT/inspected"
  if [[ $4 == *dyna.stack* ]]; then
   if [[ $SCENARIO == 'wrong owner' ]]; then echo box_2; else echo box_1; fi
  else echo "local 0 $ROOT/volumes/$5/_data"; fi;;
 'info --format') echo "$ROOT/volumes";;
 'unshare perl') shift; exec "$@";;
 *) exit 125;;
esac`, 0700)
			base := root + "/locks/box-box_1"
			write(t, base+".lock", "unchanged", 0600)
			write(t, base+".rotate", "", 0600)
			write(t, base+".epoch", "12\n", 0600)
			state := root + "/volumes/dyna-box-box_1/_data/state"
			write(t, filepath.Dir(state)+"/work/keep", "work", 0600)
			history := []byte("box_1\n")
			switch scenario {
			case "compose", "wrong owner", "compose state":
				stack := root + "/volumes/dyna-box-box_1-db_cache-1/_data/"
				write(t, stack+"data/keep", "work", 0600)
				if scenario == "compose state" {
					write(t, stack+"state/agy/sentinel", "PRIVATE SENTINEL", 0600)
				}
			case "missing epoch":
				history = []byte("box_2\n")
			case "orphan":
				write(t, root+"/volumes/dyna-box-box_2/_data/work/keep", "work", 0600)
			case "busy":
				f, err := os.Open(base + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			case "linked state":
				if err := os.Symlink(filepath.Dir(state)+"/work", state); err != nil {
					t.Fatal(err)
				}
			case "broken link":
				if err := os.Mkdir(state, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", state+"/agy"); err != nil {
					t.Fatal(err)
				}
			case "private state":
				write(t, state+"/agy/sentinel", "PRIVATE SENTINEL", 0600)
			}
			out, err := shell(t, history, agyInventoryScript, root, "hold")
			if (scenario == "clean" || scenario == "compose") != (err == nil) || bytes.Contains(out, []byte("PRIVATE SENTINEL")) {
				t.Fatalf("%v, output %q", err, out)
			}
			want := "history box_1 12\nvolume box_1 12\n"
			if scenario == "compose" {
				want += "volume box_1-db_cache-1 12\n"
			}
			if err == nil && string(out) != want+"complete hold\n" {
				t.Fatal(string(out))
			}
			for path, want := range map[string]string{base + ".lock": "unchanged", base + ".epoch": "12\n", filepath.Dir(state) + "/work/keep": "work"} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Fatalf("changed %s", path)
				}
			}
			if scenario == "private state" {
				if _, err := os.Stat(state + "/agy/sentinel"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAgyQuarantineFollowsTheSSHMaster(t *testing.T) {
	ctx := t.Context()
	r := &runner{body: "complete held\n"}
	h := newTestHost(t, r)
	h.SetBoxCutover(func(context.Context) (string, func(), error) { return "held", func() {}, nil })
	f := box.Forward{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/s"}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	r.status = 35
	r.dead = true
	r.calls = nil
	if err := h.AddForward(ctx, f); err == nil {
		t.Fatal("restored a box forward on an unverified host")
	}
	for _, args := range r.calls {
		if slices.Contains(args, "forward") {
			t.Fatal("restored forward before retirement check")
		}
	}
	r.status = 0
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.calls, func(args []string) bool { return slices.Contains(args, "forward") }) {
		t.Fatal("clean host did not recover")
	}
}

func TestAgyInventoryOnlyUsesTheRegisteredMaster(t *testing.T) {
	ctx := WithRemoteCancellation(t.Context())
	r := &runner{body: "complete proof\n"}
	h := newTestHost(t, r)
	if _, err := h.VerifyAgyRetired(ctx, "user@host", "proof", nil); err == nil {
		t.Fatal("created a master to verify a detached host")
	}
	h.restored = true
	if _, err := h.VerifyAgyRetired(ctx, "user@other", "proof", nil); err == nil {
		t.Fatal("verified a different registration's destination")
	}
	h.pendingCancels["pending"] = struct{}{}
	if _, err := h.VerifyAgyRetired(ctx, "user@host", "proof", nil); err == nil || len(r.calls) != 0 {
		t.Fatalf("ran recovery during an inventory: %v %v", err, r.calls)
	}
	delete(h.pendingCancels, "pending")
	if _, err := h.VerifyAgyRetired(ctx, "user@host", "proof", nil); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || !slices.Contains(r.calls[0], h.socket) || !slices.Contains(r.calls[0], "ProxyCommand=false") || h.agyRetired.Load() != nil {
		t.Fatalf("inventory did not stay on the registered master or populated the launch cache: %v", r.calls)
	}
}
