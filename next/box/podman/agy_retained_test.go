package podman

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestInspectAgyRegistration(t *testing.T) {
	r := &runner{body: "root /volumes\nvolume box_1 dyna-box-box_1 4 1:2:1:3:10\ncomplete held\n"}
	h := newTestHost(t, r)
	ctx := WithRemoteCancellation(t.Context())
	if _, err := h.InspectAgy(ctx, "user@host", "held"); err == nil {
		t.Fatal("accepted a missing master")
	}
	h.restored = true
	if _, err := h.InspectAgy(ctx, "user@other", "held"); err == nil {
		t.Fatal("accepted another destination")
	}
	h.pendingCancels["pending"] = struct{}{}
	if _, err := h.InspectAgy(ctx, "user@host", "held"); err == nil || len(r.calls) > 0 {
		t.Fatal("recovered an uncertain command")
	}
	delete(h.pendingCancels, "pending")
	if _, err := h.InspectAgy(ctx, "user@host", "held"); !errors.Is(err, errUnproven) || len(r.calls) > 0 {
		t.Fatal("accepted a missing master socket")
	}
	write(t, h.socket, "fixture", 0600)
	inspection, err := h.InspectAgy(ctx, "user@host", "held")
	got := inspection.Retained
	if err != nil || len(got) != 1 || got[0].Box != "box_1" || got[0].Epoch != 4 || len(got[0].Digest) != 64 {
		t.Fatalf("got %v, %v", got, err)
	}
	if len(r.calls) != 1 || !slices.Contains(r.calls[0], "ProxyCommand=false") || slices.Contains(r.calls[0], h.socket) || h.agyProof.Load() != nil {
		t.Fatal("registration proof recovered, reconnected, or primed launch")
	}
	pin := r.calls[0][slices.Index(r.calls[0], "-S")+1]
	if !inspection.Current(h) || inspection.Current(nil) || inspection.Current(newTestHost(t, r)) {
		t.Fatal("batch check did not bind the inspected driver")
	}
	inspection.Release()
	if inspection.Current(h) {
		t.Fatal("released observation remained current")
	}
	if _, err := os.Lstat(pin); !os.IsNotExist(err) {
		t.Fatal("the temporary inventory pin survived the observation")
	}
	r.status = 33
	r.body = "SENSITIVE SENTINEL"
	if _, err := h.InspectAgy(ctx, "user@host", "held"); err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("exposed output: %v", err)
	}
}

func TestInspectAgyHoldsOnlyThePinThroughTheBatch(t *testing.T) {
	for _, change := range []string{"generation", "unlink", "replace"} {
		t.Run(change, func(t *testing.T) {
			r := &runner{body: "root /volumes\ncomplete held\n"}
			h := newTestHost(t, r)
			h.restored = true
			write(t, h.socket, "original", 0600)
			inspection, err := h.InspectAgy(t.Context(), h.destination, "held")
			if err != nil {
				t.Fatal(err)
			}
			defer inspection.Release()
			if len(h.gate) != 0 || !inspection.Current(h) {
				t.Fatal("inspection held the gate or lost the master")
			}
			if change == "generation" {
				h.generation.Add(1)
			} else {
				if err := os.Remove(h.socket); err != nil {
					t.Fatal(err)
				}
				if change == "replace" {
					write(t, h.socket, "new", 0600)
				}
			}
			if inspection.Current(h) || len(r.calls) != 1 {
				t.Fatal("batch reconnected or accepted a changed master")
			}
		})
	}
}

func TestInspectAgyRejectsMasterReplacement(t *testing.T) {
	r := &movedMaster{runner: runner{body: "root /volumes\ncomplete held\n"}}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.restored = true
	r.stable = h.socket
	write(t, h.socket, "original", 0600)
	if _, err := h.InspectAgy(t.Context(), h.destination, "held"); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
		t.Fatalf("accepted replaced master: %v", err)
	}
	pin := r.calls[0][slices.Index(r.calls[0], "-S")+1]
	if pin == h.socket {
		t.Fatal("inventory followed a mutable control path")
	}
	if _, err := os.Lstat(pin); !os.IsNotExist(err) {
		t.Fatal("leaked inventory pin after master change")
	}
	if err := os.Remove(h.socket); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("some-other-master", h.socket); err != nil {
		t.Fatal(err)
	}
	if _, err := h.InspectAgy(t.Context(), h.destination, "held"); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
		t.Fatal("followed a control socket symlink")
	}
}

func TestInspectAgyInertGeneration(t *testing.T) {
	for _, scenario := range []string{"clean", "state", "bind", "running", "paused", "restart", "active sidecar", "cross pod", "missing infra", "changed", "process", "alias", "linked state", "broken state", "orphan", "prune alias", "unknown owner", "busy", "no inspect", "foreign mount", "parent mount", "provider", "writable bind"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			write(t, root+"/pgrep", "#!/bin/bash\n[[ $SCENARIO == process ]]\n", 0700)
			write(t, root+"/podman", `#!/bin/bash
set -eu
main=$(printf %064d 1)
side=$(printf %064d 2)
infra=$(printf %064d 3)
pod=$(printf %064d 4)
vol=$ROOT/volumes/dyna-box-box_1/_data
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'ps -aq') printf '%s\n' "$main" "$side" "$infra";;
 'pod ps') echo "$pod dyna-pod-box_1";;
 'volume ls')
  if [[ $6 == label=dyna.stack ]]; then
   if [[ $SCENARIO == 'prune alias' ]]; then echo other; fi
  else echo dyna-box-box_1; fi
  echo dyna-box-box_1-cache;;
 'volume inspect')
  if [[ $4 == *dyna.stack* ]]; then
   if [[ $SCENARIO == 'unknown owner' ]]; then echo box_2; else echo box_1; fi
  else echo "local 0 $ROOT/volumes/$5/_data"; fi;;
 'unshare perl') shift; exec "$@";;
 'container inspect')
  if [[ $4 == *'printf '* ]]; then
   if [[ $SCENARIO == alias ]]; then printf '%s\0' "$ROOT/alias"; fi
   if [[ $SCENARIO == provider ]]; then printf '%s\0' "$ROOT/agy/tokens/private"; fi
   exit 0
  fi
  [[ $SCENARIO != 'no inspect' ]] || exit 0
  if flock -xn "$ROOT/locks/box-box_1.lock" true; then exit 90; fi
  status=exited; side_status=exited; side_pod=$pod; restart=no; mounts=
  source=$ROOT/agy/accounts/main; target=/opt/agy/account; rw=false
  case $SCENARIO in
   running|paused) status=$SCENARIO;;
   restart) restart=always;;
   'active sidecar') side_status=running;;
   'cross pod') side_pod=$(printf %064d 5);;
   changed) if [[ -e $ROOT/inspected ]]; then status=running; else touch "$ROOT/inspected"; fi;;
   'foreign mount') source=$ROOT/other;;
   'parent mount') source=$ROOT; target=/data;;
   'writable bind') rw=true;;
  esac
  case $SCENARIO in
   bind|'foreign mount'|'parent mount'|'writable bind') mounts=",{\"Type\":\"bind\",\"Source\":\"$source\",\"Destination\":\"$target\",\"RW\":$rw}";;
  esac
  cat <<JSON
{"ID":"$main","Name":"box_1","Box":"box_1","Status":"$status","Pod":"$pod","Restart":"$restart","Mounts":[{"Type":"volume","Source":"$vol","Destination":"/box","Name":"dyna-box-box_1"}$mounts]}
{"ID":"$side","Name":"dyna-sidecar-box_1-db","Stack":"box_1","Status":"$side_status","Pod":"$side_pod","Mounts":[{"Type":"volume","Source":"$ROOT/volumes/dyna-box-box_1-cache/_data","Destination":"/data","Name":"dyna-box-box_1-cache"}]}
JSON
  if [[ $SCENARIO != 'missing infra' ]]; then
   echo "{\"ID\":\"$infra\",\"Name\":\"dyna-pod-box_1-infra\",\"Stack\":\"box_1\",\"Status\":\"exited\",\"Pod\":\"$pod\",\"Infra\":true,\"Mounts\":[]}"
  fi;;
 *) exit 125;;
esac`, 0700)
			base := root + "/locks/box-box_1"
			write(t, base+".lock", "untouched", 0600)
			write(t, base+".rotate", "", 0600)
			write(t, base+".epoch", "20\n", 0600)
			dir := root + "/volumes/dyna-box-box_1/_data"
			write(t, dir+"/work/keep", "work", 0600)
			write(t, root+"/volumes/dyna-box-box_1-cache/_data/db/keep", "db", 0600)
			switch scenario {
			case "clean", "bind":
			case "alias":
				if err := os.Symlink(dir, root+"/alias"); err != nil {
					t.Fatal(err)
				}
			case "linked state", "broken state":
				target := dir + "/state"
				if scenario == "broken state" {
					target += "/agy"
					if err := os.Mkdir(filepath.Dir(target), 0700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink("missing", target); err != nil {
					t.Fatal(err)
				}
			case "orphan":
				write(t, root+"/volumes/dyna-box-box_2/_data/x", "x", 0600)
			case "busy":
				f, err := os.Open(base + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			default:
				write(t, dir+"/state/agy/private", "SENSITIVE SENTINEL", 0600)
			}
			out, err := shell(t, nil, agyRetainedScript, root, "held")
			if bytes.Contains(out, []byte("SENSITIVE SENTINEL")) || bytes.Contains(out, []byte("tokens/private")) {
				t.Fatal("private output")
			}
			if err == nil {
				got, parseErr := retainedNamespaces(out, root, "held")
				err = parseErr
				if scenario == "clean" && len(got) != 0 {
					t.Fatalf("unexpected findings %v", got)
				}
				if scenario == "bind" || scenario == "state" {
					if len(got) != 1 || got[0].Epoch != 20 || got[0].Box != "box_1" {
						t.Fatalf("got %v, %v", got, err)
					}
					changed, err := retainedNamespaces(bytes.Replace(out, []byte("dyna-sidecar-box_1-db"), []byte("dyna-sidecar-box_1-redis"), 1), root, "held")
					if err != nil || len(changed) != 1 || changed[0].Digest == got[0].Digest {
						t.Fatal("digest did not cover the whole generation")
					}
				}
			}
			if (scenario == "clean" || scenario == "state" || scenario == "bind") != (err == nil) {
				t.Fatalf("unexpected result: %v", err)
			}
			for file, want := range map[string]string{base + ".lock": "untouched", base + ".epoch": "20\n", dir + "/work/keep": "work"} {
				if got, err := os.ReadFile(file); err != nil || string(got) != want {
					t.Fatalf("modified %s", file)
				}
			}
		})
	}
}
