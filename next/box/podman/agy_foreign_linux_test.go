package podman

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"text/template"

	"github.com/resident-labs/dyna/box"
)

// Exercise the inspection projection itself: never forward foreign label
// values or change the bytes digested for a retained Dyna generation.
func TestForeignLabels(t *testing.T) {
	projection := template.Must(template.New("inspect").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
	}).Parse(agyContainerFormat))
	for _, key := range []string{"x", "dyna.run", "dyna.ci", "dyna.box", "dyna.stack"} {
		var b strings.Builder
		err := projection.Execute(&b, map[string]any{"Config": map[string]any{"Labels": map[string]string{key: "PRIVATE"}}, "State": map[string]any{"Pid": 2}})
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(b.String()), &row); err != nil {
			t.Fatal(err)
		}
		if key == "dyna.box" || key == "dyna.stack" {
			if _, changed := row["Dyna"]; changed {
				t.Fatal("changed existing generation")
			}
			continue
		}
		if strings.Contains(b.String(), "PRIVATE") || (row["Dyna"] == "") != (key == "x") {
			t.Fatalf("label %q: %s", key, &b)
		}
	}
}

// Two unrelated consumers, two cold filesystems. Only the proc tables,
// Podman and the resolver sentinel are synthetic. The locked shell still
// executes both inspections and Go still checks the unchanged mount rows.
func TestColdForeignBinds(t *testing.T) {
	base := t.TempDir()
	root := base + "/data"
	write(t, root+"/volumes/.keep", "", 0600)
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE_PERL", perl)
	t.Setenv("BASE", base)
	t.Setenv("TEST_PROC", base+"/host")
	t.Setenv("PATH", base+":"+os.Getenv("PATH"))
	write(t, base+"/perl", `#!/bin/bash
set -eu
script=${2/'my $proc = "/proc";'/'my $proc = $ENV{TEST_PROC};'}
shift 2
exec "$FIXTURE_PERL" -e "$script" "$@"`, 0700)
	write(t, base+"/pgrep", "#!/bin/bash\nexit 1", 0700)
	write(t, base+"/realpath", `#!/bin/bash
if [[ $3 == "$BASE/cold "* || $3 == "$BASE/alias"* ]]; then touch "$BASE/lookup"; exit 99; fi
if [[ $1 == -m ]]; then touch "$BASE/ordinary"; fi
exec /usr/bin/realpath "$@"`, 0700)
	write(t, base+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'ps -aq') printf '%064d\n' 1 2;;
 'info --format') echo "$BASE/data/volumes";;
 'pod ps'|'volume ls') ;;
 'container inspect')
  cat "$BASE/rows"
  if [[ -e $BASE/started ]]; then
   case $MODE in
    pid) sed -i 's/1234/1235/' "$BASE/peer/41/stat";;
    mount) sed -i 's/^21 /31 /' "$BASE/host/self/mountinfo";;
    ns) ln -sfn 'mnt:[333]' "$BASE/peer/41/ns/mnt";;
    changed) sed -i 's/demo/other/g' "$BASE/rows";;
   esac
  fi
  touch "$BASE/started";;
 'unshare perl') shift; export TEST_PROC=$BASE/peer; exec "$@";;
 *) exit 125;;
esac`, 0700)
	if err := os.Symlink(base+"/cold 1", base+"/alias"); err != nil {
		t.Fatal(err)
	}
	const top = "10 0 8:1 / / rw - ext4 disk rw\n"
	table := top
	var rows string
	files := map[string]string{"peer/sys/kernel/random/boot_id": "12345678-abcd-0000-0000-000000000000\n"}
	namespaces := map[string]int{"host/self": 10, "peer/self": 11}
	for i := 1; i <= 2; i++ {
		pid := fmt.Sprint(i + 40)
		dir := "peer/" + pid
		namespaces[dir] = i + 100
		id := fmt.Sprintf("%064d", i)
		point := fmt.Sprintf("%s/cold %d", base, i)
		table += fmt.Sprintf("%d 10 0:50%d / %s rw - fuse.rclone PRIVATE rw\n", 20+i, i, strings.ReplaceAll(point, " ", `\040`))
		rows += fmt.Sprintf(`{"ID":%q,"Name":"demo%d","Box":"","Stack":"","Dyna":"","Pod":"","Infra":false,"Status":"running","PID":%s,"Mounts":[{"Type":"volume","Source":"%s/volumes/demo%d/_data","Name":"demo%d","Destination":"/box"},{"Type":"bind","Source":"%s/team/shared","Destination":"/box/shared","RW":true},{"Type":"bind","Source":"%s/local","Destination":"/ordinary","RW":true}]}`+"\n", id, i, pid, root, i, i, point, base)
		files[dir+"/stat"] = pid + " (init) S 1 " + strings.Repeat("0 ", 17) + "1234 0\n"
		files[dir+"/status"] = "NSpid:\t" + pid + "\t1\n"
		files[dir+"/cgroup"] = "0::/user.slice/libpod-" + id + ".scope\n"
		files[dir+"/mountinfo"] = top + "11 10 8:1 /volumes/demo /box rw - ext4 disk rw\n" + fmt.Sprintf("12 11 0:50%d /team/shared /box/shared rw - fuse.rclone PRIVATE rw\n", i)
	}
	files["host/self/mountinfo"] = table
	files["peer/self/mountinfo"] = strings.Replace(table, "21 10", "51 10", 1)
	files["rows"] = rows
	for dir, n := range namespaces {
		path := base + "/" + dir + "/ns"
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fmt.Sprintf("mnt:[%d]", n), path+"/mnt"); err != nil {
			t.Fatal(err)
		}
	}
	const host = "host/self/mountinfo"
	const init = "peer/41/mountinfo"
	for _, tc := range []struct{ name, path, from, to string }{
		{"valid", "", "", ""},
		{"stopped", "rows", "running", "exited"},
		{"dyna", "rows", `"Dyna":""`, `"Dyna":"1"`},
		{"run", "rows", `"Name":"demo1"`, `"Name":"run_1"`},
		{"pod", "rows", `"Pod":""`, `"Pod":"other"`},
		{"wrong destination", "rows", "/box/shared", "/other"},
		{"readonly", "rows", `"RW":true`, `"RW":false`},
		{"parent", "rows", `"Destination":"/box"`, `"Destination":"/else"`},
		{"duplicate", "rows", "cold 2", "cold 1"},
		{"symlink", "rows", "cold 1", "alias"},
		{"ordinary ancestor", "rows", base + "/local", base},
		{"wrong cgroup", "peer/41/cgroup", "libpod-", "other-"},
		{"not init", "peer/41/status", "\t1\n", "\t2\n"},
		{"no PID", "rows", `"PID":41`, `"PID":0`},
		{"partial table", init, "PRIVATE rw\n", "PRIVATE rw"},
		{"root", init, "/team/shared", "/other/shared"},
		{"device", init, "0:501", "0:508"},
		{"shadow", init, "12 11", "12 10"},
		{"nested", init, top, top + "99 12 1:1 / /box/shared/sub rw - ext4 disk rw\n"},
		{"alias", host, top, top + "99 10 0:501 / /else rw - fuse.rclone PRIVATE rw\n"},
		{"subtree", host, "0:501 / ", "0:501 /sub "},
		{"wrong fs", host, "fuse.rclone", "fuse.other"},
		{"host only", "peer/self/mountinfo", "0:501", "0:599"},
		{"peer only", host, table, top},
		{"no mount", init, "/box/shared", "/box/other"},
		{"managed tag", host, "PRIVATE", "dyna-share-test"},
		{"wrong service", init, "PRIVATE", "other"},
		{"pid", "", "", ""},
		{"mount", "", "", ""},
		{"changed", "", "", ""},
		{"ns", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MODE", tc.name)
			_ = os.Remove(base + "/started")
			for path, body := range files {
				if path == tc.path {
					if !strings.Contains(body, tc.from) {
						t.Fatal("invalid fixture change")
					}
					body = strings.Replace(body, tc.from, tc.to, 1)
				}
				write(t, base+"/"+path, body, 0600)
			}
			out, err := shell(t, nil, agyRetainedScript, root, "held", root+"/share/rooms")
			if strings.Contains(string(out), "PRIVATE") || strings.Contains(string(out), "cold:") {
				t.Fatal("leaked mount evidence")
			}
			if _, e := os.Stat(base + "/lookup"); !os.IsNotExist(e) {
				t.Fatal("looked up cold source")
			}
			if tc.name == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(base + "/ordinary"); err != nil {
					t.Fatal("skipped ordinary canonicalization")
				}
				if got, err := retainedNamespaces(out, root, "held", box.AgyWorkspaces{}); err != nil || len(got) != 0 {
					t.Fatalf("inventory %v: %v", got, err)
				}
			} else if err == nil {
				t.Fatal("accepted unproved consumer")
			}
		})
	}
}
