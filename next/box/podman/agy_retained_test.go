package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInspectAgyRegistration(t *testing.T) {
	r := &runner{body: "root /volumes\nvolume box_1 dyna-box-box_1 4 1:2:1:3:10\ncomplete held\n"}
	h := newTestHost(t, r)
	ctx := WithRemoteCancellation(t.Context())
	if _, err := h.InspectAgy(ctx, "user@host", "held", false); InventoryStage(err) != "master" {
		t.Fatal("accepted a missing master")
	}
	h.restored = true
	if _, err := h.InspectAgy(ctx, "user@other", "held", false); err == nil {
		t.Fatal("accepted another destination")
	}
	h.pendingCancels["pending"] = struct{}{}
	if _, err := h.InspectAgy(ctx, "user@host", "held", false); InventoryStage(err) != "master" || len(r.calls) > 0 {
		t.Fatal("recovered an uncertain command")
	}
	delete(h.pendingCancels, "pending")
	if _, err := h.InspectAgy(ctx, "user@host", "held", false); !errors.Is(err, errUnproven) || len(r.calls) > 0 {
		t.Fatal("accepted a missing master socket")
	}
	write(t, h.socket, "fixture", 0600)
	inspection, err := h.InspectAgy(ctx, "user@host", "held", false)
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
}

func TestInventoryStage(t *testing.T) {
	r := &runner{body: "SENSITIVE SENTINEL"}
	h := newTestHost(t, r)
	h.restored = true
	write(t, h.socket, "fixture", 0600)
	for status, want := range map[int]string{
		0: "transport", 31: "prerequisites", 32: "process", 33: "snapshot", 34: "namespace", 35: "volume",
		70: "namespace-missing", 71: "namespace-unsafe", 72: "namespace-open", 73: "namespace-busy",
		74: "namespace-identity", 75: "namespace-epoch-read", 76: "namespace-epoch-invalid",
		36: "changed", 37: "provider", 38: "container", 39: "process", 124: "deadline", 137: "deadline", 255: "unclassified",
		80: "volume-limit", 81: "volume-disk", 82: "volume-name", 83: "volume-labels", 84: "volume-inspect", 85: "volume-unshare",
		86: "volume-rows", 87: "volume-missing", 88: "volume-metadata", 89: "volume-directory", 90: "volume-output",
	} {
		r.status = status
		_, err := h.InspectAgy(t.Context(), h.destination, "held", false)
		if err == nil || InventoryStage(fmt.Errorf("PRIVATE: %w", err)) != want || strings.Contains(err.Error(), "SENTINEL") {
			t.Fatalf("status %d: %v, want %s", status, err, want)
		}
	}
	r.status = 0
	r.body = "root /volumes\nvolume box_1 dyna-box-box_1-cache 1 1:2\ncomplete held\n"
	if _, err := h.InspectAgy(t.Context(), h.destination, "held", false); InventoryStage(err) != "volume-parent" {
		t.Fatalf("missing primary: %v", err)
	}
	r.missingFrame = true
	if _, err := h.InspectAgy(t.Context(), h.destination, "held", false); InventoryStage(err) != "transport" {
		t.Fatalf("missing frame: %v", err)
	}
	if InventoryStage(nil) != "" || InventoryStage(context.DeadlineExceeded) != "deadline" || InventoryStage(errors.New("PRIVATE")) != "unclassified" {
		t.Fatal("uncontrolled inventory stage")
	}
}

func TestInspectAgyHoldsOnlyThePinThroughTheBatch(t *testing.T) {
	for _, change := range []string{"generation", "unlink", "replace"} {
		t.Run(change, func(t *testing.T) {
			r := &runner{body: "root /volumes\ncomplete held\n"}
			h := newTestHost(t, r)
			h.restored = true
			write(t, h.socket, "original", 0600)
			inspection, err := h.InspectAgy(t.Context(), h.destination, "held", false)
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
	if _, err := h.InspectAgy(t.Context(), h.destination, "held", false); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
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
	if _, err := h.InspectAgy(t.Context(), h.destination, "held", false); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
		t.Fatal("followed a control socket symlink")
	}
}

func TestInspectAgyInertGeneration(t *testing.T) {
	// Vendor commands may themselves exit with our codes. The script must
	// report the failing check, never the vendor status or stderr.
	wantExit := map[string]int{
		"snapshot failure": 33, "mount failure": 38, "process failure": 39, "process": 32, "busy": 73, "changed": 36,
		"missing rotate": 70, "linked rotate": 71, "rotated": 74, "empty epoch": 75, "invalid epoch": 76,
		"late disk": 36, "provider": 38,
		"oversized names": 80, "oversized metadata": 80, "orphan": 81, "bad name": 82, "prune alias": 83,
		"failed inspect": 84, "empty failed inspect": 84, "failed unshare": 85, "failed perl": 85, "bad json": 86, "duplicate row": 86, "extra row": 86,
		"missing row": 87, "wrong name": 87, "unknown owner": 88, "wrong driver": 88, "options": 88, "wrong path": 88,
		"linked volume": 89, "linked data": 89, "linked state": 89, "broken state": 89, "missing identity": 90, "bad identity": 90,
	}
	wantStage := map[string]string{
		"running": "active", "restart": "active", "active sidecar": "active",
		"duplicate identity": "volume-alias", "foreign mount": "container", "no inspect": "container",
	}
	for _, scenario := range []string{
		"missing rotate", "linked rotate", "rotated", "empty epoch", "invalid epoch",
		"clean", "state", "bind", "running", "paused", "restart", "active sidecar", "cross pod", "missing infra", "changed", "process", "alias", "linked state", "broken state", "orphan", "prune alias", "unknown owner", "busy", "no inspect", "foreign mount", "parent mount", "provider", "writable bind",
		"linked volume", "linked data", "wrong driver", "options", "wrong path", "missing row", "duplicate row", "extra row", "wrong name", "bad json", "failed inspect", "failed unshare", "duplicate identity", "missing identity", "bad identity", "oversized names", "oversized metadata", "late disk", "late volume", "late container", "late pod", "snapshot failure", "process failure", "mount failure", "empty failed inspect", "bad name", "failed perl",
	} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			write(t, root+"/pgrep", "#!/bin/bash\n[[ $SCENARIO != 'process failure' ]] || exit 2\n[[ $SCENARIO == process ]]\n", 0700)
			write(t, root+"/podman", `#!/bin/bash
set -eu
main=$(printf %064d 1)
side=$(printf %064d 2)
infra=$(printf %064d 3)
pod=$(printf %064d 4)
vol=$ROOT/volumes/dyna-box-box_1/_data
if [[ $SCENARIO == 'snapshot failure' && $1 == ps ]]; then echo PRIVATE >&2; exit 37; fi
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'ps -aq') printf '%s\n' "$main" "$side" "$infra"; if [[ $SCENARIO == 'late container' && -e $ROOT/collected ]]; then printf '%064d\n' 9; fi;;
 'pod ps') touch "$ROOT/listed-pods"; echo "$pod dyna-pod-box_1"; if [[ $SCENARIO == 'late pod' && -e $ROOT/collected ]]; then printf '%064d dyna-pod-box_2\n' 9; fi;;
 'volume ls')
  if [[ $SCENARIO == 'bad name' && $6 != label=dyna.stack ]]; then echo dyna-box-other; fi
  if [[ $SCENARIO == 'oversized names' ]]; then printf '%0524289d\n' 1; exit 0; fi
  if [[ $SCENARIO == 'late volume' && -e $ROOT/collected ]]; then echo dyna-box-box_2; fi
  if [[ $6 == label=dyna.stack ]]; then
   if [[ $SCENARIO == 'prune alias' ]]; then echo other; fi
  else echo dyna-box-box_1; fi
  echo dyna-box-box_1-cache;;
 'volume inspect')
  [[ $5 == -- && $# == 7 && $6 == dyna-box-box_1 && $7 == dyna-box-box_1-cache ]] || exit 125
  driver=local options=0 path=$vol owner=box_1 name=$7
  case $SCENARIO in
   'empty failed inspect') echo PRIVATE >&2; exit 37;;
   'unknown owner') owner=box_2;;
   'wrong driver') driver=other;;
   options) options=1;;
   'wrong path') path=$ROOT/NEVER_READ_THIS_PATH;;
   'duplicate row') name=$6;;
   'extra row') echo '["extra","local",0,"/other",""]';;
   'wrong name') name=dyna-box-box_1-other;;
   'bad json') echo 'NEVER_READ_THIS_PATH';;
   'oversized metadata') printf '%8388609s' ' ';;
   'late disk') mkdir "$ROOT/volumes/dyna-box-box_2";;
  esac
  printf '["%s","local",0,"%s/volumes/%s/_data","%s"]\n' "$name" "$ROOT" "$7" "$owner"
  if [[ $SCENARIO == 'missing row' ]]; then exit 0; fi
  printf '["%s","%s",%s,"%s",""]\n' "$6" "$driver" "$options" "$path"
  touch "$ROOT/collected"
  [[ $SCENARIO != 'failed inspect' ]] || exit 125;;
 'unshare perl')
  case $SCENARIO in
   'failed perl') cat >/dev/null; echo PRIVATE >&2; exit 37;;
   'duplicate identity') cat >/dev/null; printf '1:2\n1:2\n';;
   'missing identity') cat >/dev/null; echo 1:2;;
   'bad identity') cat >/dev/null; printf '1:2\nNEVER_READ_THIS_PATH\n';;
   *) shift; "$@"; [[ $SCENARIO != 'failed unshare' ]] || exit 125;;
  esac;;
 'container inspect')
  if [[ $4 == *'printf '* ]]; then
   if [[ $SCENARIO == 'mount failure' ]]; then echo PRIVATE >&2; exit 32; fi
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
			epoch := "20\n"
			if scenario == "empty epoch" {
				epoch = ""
			} else if scenario == "invalid epoch" {
				epoch = "0\n"
			}
			write(t, base+".epoch", epoch, 0600)
			dir := root + "/volumes/dyna-box-box_1/_data"
			write(t, dir+"/work/keep", "work", 0600)
			write(t, root+"/volumes/dyna-box-box_1-cache/_data/db/keep", "db", 0600)
			switch scenario {
			case "clean", "bind":
			case "alias":
				if err := os.Symlink(dir, root+"/alias"); err != nil {
					t.Fatal(err)
				}
			case "linked volume", "linked data":
				target := dir
				if scenario == "linked volume" {
					target = filepath.Dir(target)
				}
				if err := os.Rename(target, root+"/elsewhere"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(root+"/elsewhere", target); err != nil {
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
			case "bad name":
				write(t, root+"/volumes/dyna-box-other/_data/x", "x", 0600)
			case "orphan":
				write(t, root+"/volumes/dyna-box-box_2/_data/x", "x", 0600)
			case "missing rotate", "linked rotate":
				if err := os.Remove(base + ".rotate"); err != nil {
					t.Fatal(err)
				}
				if scenario == "linked rotate" {
					if err := os.Symlink("missing", base+".rotate"); err != nil {
						t.Fatal(err)
					}
				}
			case "rotated":
				write(t, root+"/flock", `#!/bin/bash
mv -f -- "$ROOT/locks/box-box_1.rotate" "$ROOT/old" && touch "$ROOT/locks/box-box_1.rotate"`, 0700)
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
			if want, ok := wantExit[scenario]; ok {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != want || len(exit.Stderr) != 0 {
					t.Fatalf("expected quiet status %d, got %v", want, err)
				}
			}
			if scenario == "oversized names" {
				if _, err := os.Stat(root + "/listed-pods"); !os.IsNotExist(err) {
					t.Fatal("oversized selection reached the next snapshot")
				}
			}
			if bytes.Contains(out, []byte("SENSITIVE SENTINEL")) || bytes.Contains(out, []byte("tokens/private")) || bytes.Contains(out, []byte("NEVER_READ_THIS_PATH")) {
				t.Fatal("private output")
			}
			if err == nil {
				got, parseErr := retainedNamespaces(out, root, "held")
				err = parseErr
				if want := wantStage[scenario]; want != "" && InventoryStage(err) != want {
					t.Fatalf("stage %q, want %q", InventoryStage(err), want)
				}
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
			for file, want := range map[string]string{base + ".lock": "untouched", base + ".epoch": epoch, dir + "/work/keep": "work"} {
				if got, err := os.ReadFile(file); err != nil || string(got) != want {
					t.Fatalf("modified %s", file)
				}
			}
		})
	}
}

func TestInspectAgyBulkVolumeInventory(t *testing.T) {
	for _, tc := range []struct{ boxes, children, calls int }{{0, 0, 15}, {1, 0, 17}, {50, 0, 17}, {50, 25, 17}} {
		t.Run(fmt.Sprintf("%d+%d", tc.boxes, tc.children), func(t *testing.T) {
			spec, root := providerFixture(t)
			proof, err := CaptureProvider(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root+"/podman", root+"/sample"); err != nil {
				t.Fatal(err)
			}
			write(t, root+"/podman", `#!/bin/bash
set -eu
root=$PROOF_ROOT
echo "$1 $2" >> "$root/calls"
# Inspect, unshare and the final snapshots all see every shared lock held.
if [[ "$1 $2" == 'volume inspect' || $1 == unshare || -e $root/scanning ]]; then
 "$FIXTURE_PERL" -MFcntl=:flock -e 'for (@ARGV) {open(my $fd,"<",$_) or die; die if flock($fd,LOCK_EX|LOCK_NB)}' -- "$root"/locks/*.{lock,rotate}
fi
case "$1 $2" in
 'info --format') if [[ $3 == '{{.Store.VolumePath}}' ]]; then echo "$root/volumes"; else exec "$root/sample" "$@"; fi;;
 'ps -aq') echo "$PROOF_ID"; printf '%064d\n' 5;;
 'pod ps') ;;
 'container inspect')
  if [[ $4 == *'dyna.provider.activation'* ]]; then exec "$root/sample" "$@"; fi
  if [[ $4 != *'printf '* ]]; then printf '{"ID":"%064d","Name":"other","Mounts":[]}\n' 5; fi;;
 'volume ls') if [[ $6 == label=dyna.stack ]]; then cat "$root/tagged"; else cat "$root/names"; fi;;
 'volume inspect')
  [[ $4 == '[{{json .Name}},{{json .Driver}},{{len .Options}},{{json .Mountpoint}},{{json (index .Labels "dyna.stack")}}]' && $5 == -- ]]
  shift 5
  [[ $(printf '%s\n' "$@") == "$(cat "$root/names")" ]]
  touch "$root/scanning"
  # The source is allowed to reply out of order.
  tac "$root/metadata-rows";;
 'unshare perl') shift 2; exec "$FIXTURE_PERL" "$@";;
 *) exit 125;;
esac`, 0700)
			var names, tagged, metadata, want strings.Builder
			fmt.Fprintf(&want, "root %s/volumes\n", root)
			for i := range tc.boxes {
				id := fmt.Sprintf("box_%02d", i)
				for _, ext := range []string{"lock", "rotate", "epoch"} {
					write(t, root+"/locks/box-"+id+"."+ext, fmt.Sprintf("%d\n", i+1), 0600)
				}
				for _, suffix := range []string{"", "-cache"} {
					name := "dyna-box-" + id + suffix
					owner := ""
					if suffix != "" {
						if i >= tc.children {
							continue
						}
						owner = id
						fmt.Fprintln(&tagged, name)
					}
					dir := root + "/volumes/" + name + "/_data"
					write(t, dir+"/work/NEVER_READ_THIS_PATH", "PRIVATE CONTENT", 0600)
					fmt.Fprintln(&names, name)
					row, err := json.Marshal([]any{name, "local", 0, dir, owner})
					if err != nil {
						t.Fatal(err)
					}
					fmt.Fprintln(&metadata, string(row))
					info, err := os.Stat(dir)
					if err != nil {
						t.Fatal(err)
					}
					stat := info.Sys().(*syscall.Stat_t)
					fmt.Fprintf(&want, "volume %s %s %d %d:%d\n", id, name, i+1, stat.Dev, stat.Ino)
				}
			}
			write(t, root+"/names", names.String(), 0600)
			write(t, root+"/tagged", tagged.String(), 0600)
			write(t, root+"/metadata-rows", metadata.String(), 0600)
			out, err := shell(t, nil, agyRetainedScript, root, "held", proof.id, proof.launch, providerObservation)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&want, "id %064d\n{\"ID\":\"%064d\",\"Name\":\"other\",\"Mounts\":[]}\ncomplete held\nprovider %s\n", 5, 5, proof.observation)
			if string(out) != want.String() {
				t.Fatal("unexpected inventory order, identity or extra data")
			}
			calls, err := os.ReadFile(root + "/calls")
			if err != nil {
				t.Fatal(err)
			}
			bulk := 0
			if tc.boxes > 0 {
				bulk = 1
			}
			if bytes.Count(calls, []byte("\n")) != tc.calls || bytes.Count(calls, []byte("volume inspect\n")) != bulk || bytes.Count(calls, []byte("unshare perl\n")) != bulk {
				t.Fatalf("unexpected commands:\n%s", calls)
			}
		})
	}
}

func TestInspectAgyMissingPrerequisites(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ROOT", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	write(t, root+"/pgrep", "#!/bin/bash\nexit 1\n", 0700)
	write(t, root+"/podman", `#!/bin/bash
set -eu
[[ -f $ROOT/available ]] || exit 127
case "$1 $2" in
 'ps -aq'|'volume ls'|'pod ps') ;;
 'info --format') echo "$ROOT/volumes";;
 *) exit 125;;
esac`, 0700)
	for _, missing := range []string{"available", "volumes", "data"} {
		if _, err := shell(t, nil, agyRetainedScript, root+"/data", "held"); err == nil {
			t.Fatalf("accepted missing %s", missing)
		}
		if _, err := os.Stat(root + "/" + missing); !os.IsNotExist(err) {
			t.Fatal("host modified by inventory")
		}
		if missing == "available" {
			write(t, root+"/available", "", 0600)
		} else if err := os.Mkdir(root+"/"+missing, 0700); err != nil {
			t.Fatal(err)
		}
	}
	out, err := shell(t, nil, agyRetainedScript, root+"/data", "held")
	if err != nil || string(out) != "root "+root+"/volumes\ncomplete held\n" {
		t.Fatalf("failed to recover after prerequisites restored: %v", err)
	}
}

// Run the actual framed command against a disposable shell, never SSH. The
// Podman stub records even an innocent-looking info or version invocation.
func TestInspectAgyPrerequisitesBeforePodman(t *testing.T) {
	root := t.TempDir()
	bin := root + "/bin"
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bash", "timeout", "mktemp", "rm", "head", "wc", "cat", "realpath"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, bin+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	data := root + "/data"
	h, err := New("user@host", t.TempDir(), "host", nativeShellRunner{}, data)
	if err != nil {
		t.Fatal(err)
	}
	h.restored = true
	write(t, h.socket, "master", 0600)
	t.Setenv("PATH", bin)
	check := func(execOnly bool, want string) {
		t.Helper()
		if _, err := h.InspectAgy(t.Context(), h.destination, "", execOnly); InventoryStage(err) != want {
			t.Fatalf("got %v, want %s", err, want)
		}
		if _, err := os.Stat(root + "/invoked"); !os.IsNotExist(err) {
			t.Fatal("invoked Podman before proving prerequisites")
		}
	}
	check(true, "data-root")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal("created data directory during inspection", err)
	}
	check(true, "podman-absent")
	write(t, bin+"/podman", "#!/bin/bash\n: > "+quote(root+"/invoked")+"\nexit 1\n", 0700)
	check(true, "exec-only-store")
	check(false, "prerequisites") // missing scanner tools
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	check(false, "data-root")
	if err := os.Remove(bin + "/timeout"); err != nil {
		t.Fatal(err)
	}
	check(false, "prerequisites") // no unbounded fallback
}

func TestInspectAgyDeadlines(t *testing.T) {
	root := t.TempDir()
	h, err := New("user@host", t.TempDir(), "host", nativeShellRunner{}, root)
	if err != nil {
		t.Fatal(err)
	}
	h.restored = true
	write(t, h.socket, "master", 0600)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	write(t, root+"/pgrep", "#!/bin/bash\nexit 1\n", 0700)
	write(t, root+"/podman", "#!/bin/bash\nexec sleep 60\n", 0700)
	if err := h.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := h.InspectAgy(wait, h.destination, "", false); InventoryStage(err) != "deadline-gate" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	h.unlock()
	probe, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	if _, err := h.InspectAgy(probe, h.destination, "", false); InventoryStage(err) != "deadline-ps" || !errors.Is(err, context.DeadlineExceeded) || probe.Err() != nil {
		t.Fatalf("remote command outlived local timeout: %v, %v", err, probe.Err())
	}
}

func TestInspectAgyDeadlineMarkers(t *testing.T) {
	r := &runner{status: 124}
	h := newTestHost(t, r)
	h.restored = true
	write(t, h.socket, "master", 0600)
	for _, tc := range []struct {
		status       int
		suffix, want string
	}{
		{124, "\x00DYNA-AGY:59\x00", "deadline-volume-bulk"},
		{137, "\x00DYNA-AGY:63\x00", "deadline-ps-final"},
		{124, "\x00DYNA-AGY:59\x00PRIVATE", "deadline"},
		{124, "\x00DYNA-AGY:99\x00", "deadline"},
		{124, "\x00DYNA-AGY:PRIVATE\x00", "deadline"},
		{33, "\x00DYNA-AGY:59\x00", "snapshot"},
		{0, "\x00DYNA-AGY:59\x00", "transport"},
	} {
		r.body, r.status = "PRIVATE"+tc.suffix, tc.status
		_, err := h.InspectAgy(t.Context(), h.destination, "", false)
		if InventoryStage(err) != tc.want || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("%d: %v, want %s", tc.status, err, tc.want)
		}
	}
}
