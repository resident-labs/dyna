package podman

import (
	"os"
	"testing"

	"github.com/resident-labs/dyna/box"
)

func TestDetachedWorkspaceNeverGrantsUse(t *testing.T) {
	const id = "box_00000000000000000000000001"
	for _, scenario := range []string{"clean", "state", "rotate", "linked", "changed", "registered missing", "consumer"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("BOX", id)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			base := root + "/locks/box-" + id
			dir := root + "/volumes/dyna-box-" + id + "/_data"
			write(t, base+".epoch", "4\n", 0600)
			write(t, base+".lock", "", 0600)
			write(t, dir+"/work/keep", "work", 0600)
			switch scenario {
			case "state":
				write(t, dir+"/state/agy/private", "private", 0600)
			case "rotate":
				write(t, base+".rotate", "", 0600)
			case "linked":
				if err := os.Symlink("missing", dir+"/state"); err != nil {
					t.Fatal(err)
				}
			}
			write(t, root+"/pgrep", "#!/bin/bash\nexit 1\n", 0700)
			write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'volume ls') if [[ $SCENARIO == 'registered missing' ]]; then echo dyna-box-box_1; fi;;
 'ps -aq') if [[ $SCENARIO == consumer ]]; then printf '%064d\n' 1; fi;;
 'container inspect') printf '{"ID":"%064d","Name":"foreign","Mounts":[{"Type":"volume","Name":"dyna-box-%s","Source":"%s/volumes/dyna-box-%s/_data","Destination":"/box"}]}\n' 1 "$BOX" "$ROOT" "$BOX";;
 'pod ps') ;;
 'unshare perl')
  shift; "$@"
  if [[ $SCENARIO == changed ]]; then touch "$ROOT/locks/box-$BOX.rotate"; fi;;
 *) exit 125;;
esac`, 0700)
			out, err := shell(t, nil, agyRetainedScript, root, "held", root+"/share/rooms")
			if err == nil {
				got, gotErr := retainedNamespaces(out, root, "held", box.AgyWorkspaces{})
				err = gotErr
				if len(got) != 0 {
					t.Fatal("registered detached volume")
				}
			}
			if scenario != "clean" {
				if err == nil {
					t.Fatal("accepted unsafe inventory")
				}
				return
			}
			if err != nil {
				t.Fatalf("clean detached directory: %v %q", err, out)
			}
			if _, err := os.Lstat(base + ".rotate"); !os.IsNotExist(err) {
				t.Fatal("inspection created a rotation lock")
			}
			for _, mode := range []string{"create", "use", "launch", "delete", "retain"} {
				out, err = shell(t, nil, guardedNamespaceScript, root, id, mode, "--expect-epoch", "4", "echo", "ran")
				if err == nil || len(out) != 0 {
					t.Fatalf("admitted %s", mode)
				}
			}
			if b, err := os.ReadFile(base + ".epoch"); err != nil || string(b) != "4\n" {
				t.Fatal("advanced epoch")
			}
		})
	}
}
