package podman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestInspectAgyPreEpoch(t *testing.T) {
	for _, scenario := range []string{"clean", "state", "stack", "container", "exists error", "missing locks", "linked locks", "partial", "dangling", "scan error", "late lock", "late container", "late state", "late metadata", "replaced", "transient", "after inventory", "first close", "guard failure", "failed wake"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			t.Setenv("SCENARIO", scenario)
			write(t, root+"/pgrep", "#!/bin/bash\nexit 1\n", 0700)
			write(t, root+"/podman", `#!/bin/bash
set -eu
v=$ROOT/volumes/dyna-box-box_A/_data
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'ps -aq'|'pod ps') ;;
 'volume ls')
  if [[ $6 != label=* ]]; then echo dyna-box-box_A; fi
  if [[ $SCENARIO == stack ]]; then echo dyna-box-box_A-cache; fi;;
 'container exists')
  [[ $3 == box_A ]] || exit 125
  if [[ $SCENARIO == 'exists error' ]]; then exit 125; fi
  if [[ $SCENARIO == container || $SCENARIO == 'late container' && -e $ROOT/seen ]]; then exit 0; fi
  exit 1;;
 'volume inspect')
  if [[ $5 != -- ]]; then
   if [[ $SCENARIO == 'guard failure' && -e $ROOT/locks/box-box_A.lock ]]; then exit 125; fi
   echo "local 0 $v"; exit 0
  fi
  driver=local
  if [[ -e $ROOT/seen ]]; then
   case $SCENARIO in
    'late lock') touch "$ROOT/locks/box-box_A.rotate";;
    'late state') mkdir -p "$v/state/agy";;
    'late metadata') driver=other;;
    replaced) mv "$v" "$ROOT/gone"; mkdir "$v";;
    transient) touch "$ROOT/locks/box-box_A.rotate"; rm "$ROOT/locks/box-box_A.rotate";;
   esac
  fi
  touch "$ROOT/seen"
  printf '["%s","%s",0,"%s",""]\n' "$6" "$driver" "$v";;
 'unshare perl') shift; exec "$@";;
 *) exit 125;;
esac`, 0700)
			dir := root + "/volumes/dyna-box-box_A/_data"
			write(t, dir+"/work/file", "unchanged", 0600)
			base := root + "/locks/box-box_A"
			if scenario != "missing locks" {
				write(t, root+"/locks/box-box_AA.epoch", "1\n", 0600)
			}
			switch scenario {
			case "state":
				write(t, dir+"/state/agy/token", "PRIVATE", 0600)
			case "stack":
				write(t, root+"/volumes/dyna-box-box_A-cache/_data/file", "", 0600)
			case "partial":
				write(t, base+".born.new", "", 0600)
			case "dangling":
				if err := os.Symlink("gone", base+".rotate"); err != nil {
					t.Fatal(err)
				}
			case "linked locks":
				if err := os.Rename(root+"/locks", root+"/elsewhere"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("elsewhere", root+"/locks"); err != nil {
					t.Fatal(err)
				}
			case "scan error":
				write(t, root+"/find", `#!/bin/bash
if [[ $1 == "$ROOT/locks" ]]; then exit 1; fi
exec /usr/bin/find "$@"`, 0700)
			}
			inspect := func() error {
				out, err := shell(t, nil, agyRetainedScript, root, "held", root+"/share/rooms")
				if err != nil {
					return err
				}
				got, err := retainedNamespaces(out, root, "held", box.AgyWorkspaces{Begun: true})
				if len(got) != 0 {
					t.Fatalf("invented retention: %v", got)
				}
				return err
			}
			err := inspect()
			switch scenario {
			case "clean", "after inventory", "first close", "guard failure", "failed wake":
			default:
				if err == nil {
					t.Fatal("unproven namespace accepted")
				}
				if scenario == "partial" || scenario == "dangling" || scenario == "scan error" {
					if _, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "read"); err == nil {
						t.Fatal("repaired uncertain generation")
					}
					if _, err := os.Lstat(base + ".epoch"); !os.IsNotExist(err) {
						t.Fatal("invented missing epoch")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if entries, err := os.ReadDir(root + "/locks"); err != nil || len(entries) != 1 || entries[0].Name() != "box-box_AA.epoch" {
				t.Fatal("inventory created namespace files", entries, err)
			}
			if scenario == "first close" {
				out, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "read")
				if err != nil || string(out) != "1\n" {
					t.Fatal("capture close epoch", string(out), err)
				}
				for _, step := range []string{"StopBox", "RemoveBox"} {
					if err := inspect(); err != nil {
						t.Fatal("reproof before", step, err)
					}
					out, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "delete", "--expect-epoch", "1", "echo", step)
					if err != nil || string(out) != step+"\n" {
						t.Fatal(step, string(out), err)
					}
				}
				return
			}
			if scenario == "guard failure" || scenario == "failed wake" {
				cmd := "true"
				if scenario == "failed wake" {
					cmd = "false"
				}
				if _, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "use", cmd); err == nil {
					t.Fatal("unexpected success")
				}
				if err := inspect(); err != nil {
					t.Fatal("failed wake stranded host", err)
				}
				return
			}
			if scenario == "after inventory" {
				write(t, dir+"/state/agy/token", "PRIVATE", 0600)
			}
			// The first wake runs EnsureSlice (use) before create or warm start.
			out, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "use", "echo", "ran")
			if scenario == "after inventory" {
				if _, e := os.Stat(base + ".epoch"); !os.IsNotExist(e) || err == nil || len(out) > 0 {
					t.Fatal("advanced through new state", err, e)
				}
				return
			}
			if err != nil || string(out) != "ran\n" || string(readNamespaceFile(t, base+".epoch")) != "2\n" {
				t.Fatal("first use failed", err)
			}
			if err := inspect(); err != nil {
				t.Fatal("ordinary generation failed reproof", err)
			}
			if out, err := shell(t, nil, guardedNamespaceScript, root, "box_A", "launch", "--expect-epoch", "0", "echo", "ran"); err == nil || len(out) > 0 {
				t.Fatal("stale epoch ran")
			}
		})
	}
}

func TestPreEpochMustBelongToAnIdleBox(t *testing.T) {
	const row = "volume box_1 dyna-box-box_1 pre-epoch 1:2\n"
	id := fmt.Sprintf("%064d", 1)
	container := "id " + id + "\n" + `{"ID":"` + id + `","Name":"other","Mounts":[]}` + "\n"
	for _, scenario := range []string{"stable", "no owner", "new owner", "wake", "changed launch", "error", "alias", "epoch zero", "pod", "name", "label", "consumer"} {
		t.Run(scenario, func(t *testing.T) {
			body := row
			switch scenario {
			case "alias":
				body += "volume box_2 dyna-box-box_2 1 1:2\n"
			case "epoch zero":
				body = strings.Replace(row, "pre-epoch", "0", 1)
			case "pod":
				body = "pod " + id + " box_1\n" + row
			case "name":
				body += strings.Replace(container, "other", "box_1", 1)
			case "label":
				body += strings.Replace(container, `"Name"`, `"Stack":"box_1","Name"`, 1)
			case "consumer":
				body += strings.Replace(container, `[]`, `[{"Type":"volume","Destination":"/box","Name":"dyna-box-box_1","Source":"/volumes/dyna-box-box_1/_data"}]`, 1)
			}
			h := newTestHost(t, &runner{body: "root /volumes\n" + body + "complete held\n"})
			h.restored = true
			write(t, h.socket, "fixture", 0600)
			reads := 0
			if scenario != "no owner" {
				h.SetAgyWorkspaces(func(context.Context) (box.AgyWorkspaces, error) {
					reads++
					w := box.AgyWorkspace{Box: "box_1", Session: "old", State: contract.BoxStopped, Want: "stop"}
					if reads == 2 {
						switch scenario {
						case "new owner":
							w.Session = "new"
						case "wake":
							w.Want = "run"
						case "changed launch":
							w.Launch++
						case "error":
							return box.AgyWorkspaces{}, errors.New("unavailable")
						}
					}
					return box.AgyWorkspaces{Owners: map[contract.BoxID]box.AgyWorkspace{w.Box: w}}, nil
				})
			}
			inspection, err := h.InspectAgy(t.Context(), h.destination, "held")
			if err == nil {
				defer inspection.Release()
			}
			if (err == nil) != (scenario == "stable") || len(inspection.Retained) != 0 {
				t.Fatalf("unexpected inventory: %+v, %v", inspection, err)
			}
		})
	}
}
