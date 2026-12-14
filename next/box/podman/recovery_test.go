package podman

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
)

func TestRemovingRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, state, inspect string
		recover              bool
	}{
		{"removing", "removing", "removing", true},
		{"inspect-removing", "exited", "removing", true},
		{"store-missing", "exited", "missing", true},
		{"typed-inspect-missing", "exited", "typed-missing", true},
		{"live-v6-missing", "exited", "live-missing", true},
		{"live-v6-extra-output", "exited", "live-extra-output", false},
		{"live-v6-extra-error", "exited", "live-extra-error", false},
		{"store-not-known", "exited", "not-known", true},
		{"storage-orphan", "exited", "storage-orphan", true},
		{"storage-wrong-id", "exited", "storage-wrong-id", false},
		{"storage-extra-error", "exited", "storage-extra-error", false},
		{"storage-multiline", "exited", "storage-multiline", false},
		{"ps-short-id", "short-id", "storage-orphan", false},
		{"running", "running", "missing", false},
		{"paused", "paused", "missing", false},
		{"unknown", "exited", "unknown", false},
		{"ambiguous-storage", "exited", "ambiguous-storage", false},
		{"unrelated-name", "exited", "unrelated-name", false},
		{"typed-unrelated-name", "exited", "typed-unrelated-name", false},
		{"typed-extra-diagnostic", "exited", "typed-extra-diagnostic", false},
		{"typed-multiline", "exited", "typed-multiline", false},
		{"extra-diagnostic", "exited", "extra-diagnostic", false},
		{"multiline-diagnostic", "exited", "multiline-diagnostic", false},
		{"blank-extra-line", "exited", "blank-extra-line", false},
		{"transport", "exited", "transport", false},
		{"operation-transport", "removing", "removing", false},
		{"operation-unknown", "removing", "removing", false},
		{"wrong-name", "other", "missing", false},
		{"ps-transport", "transport", "missing", false},
		{"multiple-names", "multiple", "missing", false},
		{"running-disagrees", "running", "removing", false},
		{"paused-disagrees", "paused", "removing", false},
	} {
		for _, mode := range []string{"recreate", "create", "warm"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, h := namespaceFixture(t)
				tools := t.TempDir()
				t.Setenv("REC_STATE", tc.state)
				t.Setenv("REC_INSPECT", tc.inspect)
				t.Setenv("REC_OP", tc.name)
				t.Setenv("REC_ID", strings.Repeat("a", 64))
				t.Setenv("REC_OTHER_ID", strings.Repeat("b", 64))
				t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
				script := `#!/bin/bash
set -eu
printf '%s\n' "$*" >> "$NS_ROOT/recovery-calls"
[ "${1:-}" != --cgroup-manager=systemd ] || shift
case "$1" in start|stop|create)
 case "$REC_OP" in operation-transport) exit 255;; operation-unknown) exit 1;; esac;;
esac
case "$1" in
 container)
 if [ "$2" = exists ]; then exit 1; fi
 [ "$2" = inspect ] || exit 92
 case "$REC_INSPECT" in *missing|storage-orphan) exit 125;; esac;;
 inspect)
 [ "$2 $3" = '--type container' ] || { echo 'Error: no such object: "b"' >&2; exit 125; }
 case "$REC_INSPECT" in
 missing) echo 'Error: no container with name or ID "b" found: no such container' >&2; exit 125;;
 not-known) echo 'Error: container b not known' >&2; exit 125;;
 typed-missing) echo 'Error: no such container "b"' >&2; exit 125;;
 live-missing) printf '[]\n'; echo 'Error: no such container "b"' >&2; exit 125;;
 storage-orphan) printf '[]\n'; printf 'Error: getting container from store "%s": container not known\n' "$REC_ID" >&2; exit 125;;
 storage-wrong-id) printf '[]\n'; printf 'Error: getting container from store "%s": container not known\n' "$REC_OTHER_ID" >&2; exit 125;;
 storage-extra-error) printf '[]\n'; printf 'Error: getting container from store "%s": container not known: extra\n' "$REC_ID" >&2; exit 125;;
 storage-multiline) printf '[]\n'; printf 'Error: getting container from store "%s": container not known\nextra\n' "$REC_ID" >&2; exit 125;;
 live-extra-output) printf '[]\nextra\n'; echo 'Error: no such container "b"' >&2; exit 125;;
 live-extra-error) printf '[]\n'; printf 'Error: no such container "b"\nextra\n' >&2; exit 125;;
 typed-unrelated-name) echo 'Error: no such container "neighbor"' >&2; exit 125;;
 typed-extra-diagnostic) echo 'Error: no such container "b": database broken' >&2; exit 125;;
 typed-multiline) printf 'Error: no such container "b"\nError: database broken\n' >&2; exit 125;;
 unknown) echo 'Error: database broken' >&2; exit 125;;
 ambiguous-storage) echo 'Error: container storage driver not known' >&2; exit 125;;
 unrelated-name) echo 'Error: no container with name or ID "neighbor" found: no such container' >&2; exit 125;;
 extra-diagnostic) echo 'Error: container b not known: database broken' >&2; exit 125;;
 multiline-diagnostic) printf 'Error: container b not known\nError: database broken\n' >&2; exit 125;;
 blank-extra-line) printf 'Error: container b not known\n\n' >&2; exit 125;;
 transport) exit 255;;
 *) echo "$REC_INSPECT";; esac;;
 ps) [ "$REC_STATE" != transport ] || exit 255
 if [[ "$*" != *'{{.ID}}'* ]]; then echo "b|$REC_STATE"; exit 0; fi
 [[ " $* " == *' --no-trunc '* ]] || exit 96
 if [ "$REC_STATE" = short-id ]; then echo 'b|exited|aaaa'; exit 0; fi
 if [ "$REC_STATE" = multiple ]; then printf 'b|removing|%s\nb-other|removing|%s\n' "$REC_ID" "$REC_OTHER_ID"; exit 0; fi
 if [ "$REC_STATE" = other ]; then echo "b-other|removing|$REC_ID"; else echo "b|$REC_STATE|$REC_ID"; fi;;
 rm)
 [ "$*" = 'rm -f b' ] || exit 91
 test -s "$NS_ROOT/locks/box-b.epoch" || exit 93
 if flock -n "$NS_ROOT/locks/box-b.lock" true; then exit 94; fi
 touch "$NS_ROOT/recovered";;
 start|stop) test -f "$NS_ROOT/recovered" || { echo 'container state improper' >&2; exit 125; };;
 create) test -f "$NS_ROOT/recovered" || exit 125;;
 pod) :;;
 *) exit 92;;
esac
`
				if err := os.WriteFile(filepath.Join(tools, "podman"), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				for _, marker := range []string{"workspace-marker", "stack-marker", "neighbor-marker"} {
					if err := os.WriteFile(filepath.Join(root, marker), []byte("keep"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				spec := box.ContainerSpec{Box: "b", Image: "image"}
				switch mode {
				case "recreate":
					err = h.CreateBox(context.Background(), spec, nil, true)
				case "create":
					err = h.CreateContainer(context.Background(), spec)
				case "warm":
					if e := h.StartContainer(context.Background(), "b"); e == nil {
						t.Fatal("warm orphan removal must retain failed start for reconciliation")
					}
					if _, statErr := os.Stat(filepath.Join(root, "recovered")); (statErr == nil) != tc.recover {
						t.Fatalf("warm recovery before recreation: %v", statErr)
					}
					err = h.CreateBox(context.Background(), spec, nil, false)
				}
				if (err == nil) != tc.recover {
					t.Fatalf("recovered=%v error=%v", tc.recover, err)
				}
				calls, _ := os.ReadFile(filepath.Join(root, "recovery-calls"))
				if strings.Contains(string(calls), "rm -f") != tc.recover {
					t.Fatalf("unexpected removal: %s", calls)
				}
				if strings.Contains(string(calls), "--volumes") || strings.Contains(string(calls), "prune") {
					t.Fatalf("volume mutation: %s", calls)
				}
				for _, marker := range []string{"workspace-marker", "stack-marker", "neighbor-marker"} {
					if b, e := os.ReadFile(filepath.Join(root, marker)); e != nil || string(b) != "keep" {
						t.Fatalf("marker %s lost: %v", marker, e)
					}
				}
			})
		}
	}
}

// Warm reconciliation uses ListContainers, not inspect. A Removing record must
// select Recreate even when its image, layout and binary labels are current.
func TestRemovingSelectsWarmRecreate(t *testing.T) {
	r := &runner{body: `[{"Labels":{"dyna.box":"b","dyna.layout":"` + box.ContainerLayout + `"},"State":"removing"},{"Labels":{"dyna.box":"healthy","dyna.layout":"` + box.ContainerLayout + `"},"State":"running"}]`}
	statuses, err := newTestHost(t, r).ListContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || !statuses[0].StaleLayout || statuses[0].Running || statuses[1].StaleLayout || !statuses[1].Running {
		t.Fatalf("warm reconciliation statuses: %+v", statuses)
	}
}
