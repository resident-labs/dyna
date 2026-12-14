package podman

import (
	"os"
	"syscall"
	"testing"
)

func TestIdleLeftoverRequiresStableLocksAndNoRunnableResources(t *testing.T) {
	for _, scenario := range []string{"idle", "locked", "linked", "partial", "extra", "changed", "epoch appeared", "container", "pod", "sidecar", "socket", "error", "active", "job", "cgroup", "systemd failed"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			base := root + "/locks/box-box_A"
			write(t, root+"/sock/box_AA/engine.sock", "", 0600)
			t.Setenv("BASE", base)
			t.Setenv("SCENARIO", scenario)
			for _, ext := range []string{"lock", "rotate", "born"} {
				write(t, base+"."+ext, "original", 0600)
			}
			tools := fakeTools(t, map[string]string{
				"podman": `case "$1 $2" in
 'container exists') [ "$SCENARIO" = error ] && exit 125; [ "$SCENARIO" = container ];;
 'pod exists') [ "$SCENARIO" = pod ];;
 'ps -aq') case "$SCENARIO" in
   sidecar) echo member;;
   changed) mv "$BASE.lock" "$BASE.old"; mv "$BASE.old" "$BASE.born"; echo new > "$BASE.lock";;
   'epoch appeared') echo 23 > "$BASE.epoch";;
  esac;;
 *) exit 125;;
esac`,
				"systemctl": `case "$SCENARIO" in
 active) echo ActiveState=active;;
 job) echo Job=42;;
 cgroup) echo ControlGroup=/running;;
 'systemd failed') exit 1;;
esac
printf 'ActiveState=inactive\nControlGroup=\nJob=\nSubState=dead\n'`,
			})
			t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
			switch scenario {
			case "locked":
				file, err := os.Open(base + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			case "linked":
				if err := os.Remove(base + ".rotate"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(base+".lock", base+".rotate"); err != nil {
					t.Fatal(err)
				}
			case "partial":
				if err := os.Remove(base + ".born"); err != nil {
					t.Fatal(err)
				}
			case "extra":
				write(t, base+".born.new", "", 0600)
			case "socket":
				write(t, root+"/sock/box_A/engine.sock", "", 0600)
			}
			out, err := shell(t, nil, idleLeftoverScript, root, "box_A", "dyna-box_A.slice", root+"/sock")
			if scenario == "idle" {
				if err != nil || string(out) != "idle\n" {
					t.Fatalf("missing idle proof: %q %v", out, err)
				}
				for _, ext := range []string{"lock", "rotate", "born"} {
					if string(readNamespaceFile(t, base+"."+ext)) != "original" {
						t.Fatal("changed " + ext)
					}
				}
			} else if err == nil || len(out) != 0 {
				t.Fatalf("accepted ambiguous history: %q %v", out, err)
			}
		})
	}
}
