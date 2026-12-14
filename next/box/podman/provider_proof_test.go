package podman

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
)

// Fake only the filesystem roots and command producers; exercise the same
// Perl normalization, process graph and metadata checks as production.
func providerFixture(t *testing.T) (ProviderSpec, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("PROOF_ROOT", root)
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE_PERL", perl)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	write(t, root+"/perl", `#!/bin/bash
set -eu
if [[ $1 == -e && $3 == -- && $# == 8 ]]; then exec "$FIXTURE_PERL" "$@"; fi # bind projection
[[ $1 == -e && $3 == -- && $# == 5 ]]
script=${2//\/proc/$PROOF_ROOT/proc}
script=${script//\/etc\/machine-id/$PROOF_ROOT/machine-id}
exec "$FIXTURE_PERL" -e "$script" -- "$4" "$5"
`, 0700)
	write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'info --format') printf '["%s/graph","%s/volumes"]\n' "$PROOF_ROOT" "$PROOF_ROOT";;
 'container inspect') [[ $3 == --format && $4 != *'.Config.Env'* && $5 == -- && $6 == "$PROOF_ID" ]]; cat "$PROOF_ROOT/metadata";;
 *) exit 99;;
esac`, 0700)
	write(t, root+"/pgrep", `#!/bin/bash
set -eu
case ${PROCESSES:-tree} in
 tree) echo 12;;
 idle) exit 1;;
 failure) exit 2;;
 bad) echo 99;;
 changed) if [[ -e $PROOF_ROOT/scanned ]]; then exit 1; else touch "$PROOF_ROOT/scanned"; echo 12; fi;;
esac`, 0700)
	spec := ProviderSpec{ID: strings.Repeat("1", 64), Name: "dyna-provider-fixture", ActivationLabel: strings.Repeat("a", 64), ReadOnlyBinds: map[string]string{
		"/opt/dyna/runtime": root + "/runtime", box.AgyBinary: root + "/program", provider.EgressDir: root + "/egress", provider.TokenPath: root + "/NEVER_READ_THIS_PATH",
	}}
	t.Setenv("PROOF_ID", spec.ID)
	var mounts [][]any
	for dest, src := range spec.ReadOnlyBinds {
		mounts = append(mounts, []any{"bind", src, dest, false})
	}
	meta := map[string]any{"id": spec.ID, "name": spec.Name, "label": spec.ActivationLabel, "status": "running", "pid": 10, "pod": "", "restart": "no", "isolation": "true:false:false:false:true:false:none:0", "tmpfs": map[string]string{"/tmp": "rw,nosuid,nodev,size=1g,mode=1777,rprivate,tmpcopyup"}, "mounts": mounts}
	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root+"/metadata", string(encoded), 0600)
	write(t, root+"/machine-id", strings.Repeat("a", 32)+"\n", 0600)
	write(t, root+"/proc/sys/kernel/random/boot_id", "00000000-abcd-0000-0000-000000000000\n", 0600)
	for _, path := range []string{"graph/keep", "volumes/keep", "runtime", "program", "egress/keep"} {
		write(t, root+"/"+path, "", 0600)
	}
	pinned := root + "/proc/10/root/opt/dyna/runtime"
	if err := os.MkdirAll(root+"/proc/10/root/opt/dyna", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(root+"/runtime", pinned); err != nil {
		t.Fatal(err)
	}
	for pid := 10; pid <= 12; pid++ {
		dir := fmt.Sprintf("%s/proc/%d", root, pid)
		write(t, dir+"/stat", fmt.Sprintf("%d (fake worker) S %d %s %d\n", pid, pid-1, strings.Repeat("0 ", 17), pid*100), 0600)
		write(t, dir+"/cgroup", "0::/user.slice/libpod-"+spec.ID+".scope\n", 0600)
		write(t, dir+"/status", fmt.Sprintf("NoNewPrivs:\t1\nCapEff:\t0000000000000000\nNSpid:\t%d\t1\n", pid), 0600)
		program := pinned
		if pid == 12 {
			program = root + "/program"
		}
		if err := os.Symlink(program, dir+"/exe"); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"pid", "net", "mnt", "ipc", "uts", "cgroup", "user"} {
			for path, id := range map[string]string{dir: "2", root + "/proc/self": "1"} {
				if pid != 10 && id == "1" {
					continue
				}
				if err := os.MkdirAll(path+"/ns", 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(kind+":["+id+"]", path+"/ns/"+kind); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return spec, root
}

func TestProviderCapture(t *testing.T) {
	spec, root := providerFixture(t)
	first, err := CaptureProvider(t.Context(), spec)
	if err != nil || first == (ProviderProof{}) || strings.Contains(fmt.Sprint(first), root) {
		t.Fatalf("fresh capture: %v", err)
	}
	t.Setenv("PROCESSES", "idle")
	if idle, err := CaptureProvider(t.Context(), spec); err != nil || first != idle {
		t.Fatalf("worker count changed process identity: %v", err)
	}
	write(t, root+"/proc/10/stat", fmt.Sprintf("10 (runtime) S 9 %s 1001\n", strings.Repeat("0 ", 17)), 0600)
	if next, err := CaptureProvider(t.Context(), spec); err != nil || first == next {
		t.Fatalf("PID reuse inherited proof: %v", err)
	}
}

func TestProviderCaptureRejectsUnownedOrUncertain(t *testing.T) {
	for _, scenario := range []string{"copy", "wrong label", "extra bind", "other token", "rw", "isolation", "changed", "failure", "bad", "cgroup", "orphan", "hidden", "other exe", "namespace", "stopped"} {
		t.Run(scenario, func(t *testing.T) {
			spec, root := providerFixture(t)
			meta := string(readNamespaceFile(t, root+"/metadata"))
			switch scenario {
			case "copy":
				spec.ID = strings.Repeat("3", 64)
			case "wrong label":
				spec.ActivationLabel = strings.Repeat("b", 64)
			case "extra bind":
				meta = strings.Replace(meta, `"mounts":[`, `"mounts":[["bind","/box","/box",false],`, 1)
			case "other token":
				spec.ReadOnlyBinds[provider.TokenPath] = root + "/other"
			case "rw":
				meta = strings.Replace(meta, `,false]`, `,true]`, 1)
			case "isolation":
				meta = strings.Replace(meta, ":none:0", ":host:0", 1)
			case "changed", "failure", "bad":
				t.Setenv("PROCESSES", scenario)
			case "cgroup":
				write(t, root+"/proc/11/cgroup", "0::/elsewhere\n", 0600)
			case "orphan":
				write(t, root+"/proc/11/stat", fmt.Sprintf("11 (worker) S 1 %s 1100\n", strings.Repeat("0 ", 17)), 0600)
			case "hidden":
				if err := os.Remove(root + "/proc/12/stat"); err != nil {
					t.Fatal(err)
				}
			case "other exe":
				if err := os.Rename(root+"/proc/11/exe", root+"/proc/12/exe"); err != nil {
					t.Fatal(err)
				}
			case "namespace":
				if err := os.Rename(root+"/proc/self/ns/pid", root+"/proc/12/ns/pid"); err != nil {
					t.Fatal(err)
				}
			case "stopped":
				meta = strings.Replace(meta, "running", "exited", 1)
			}
			write(t, root+"/metadata", meta, 0600)
			got, err := CaptureProvider(t.Context(), spec)
			if !errors.Is(err, errProviderProof) || got != (ProviderProof{}) {
				t.Fatalf("accepted %s", scenario)
			}
		})
	}
}

func TestProviderCaptureReportsOnlyFixedReasons(t *testing.T) {
	for scenario, reason := range map[string]string{
		"raw flag": "tmpfs-options", "extra option": "tmpfs-options", "duplicate": "tmpfs-options", "extra tmpfs": "tmpfs-count",
		"inspect": "inspect", "hidden init": "init-process", "init scope": "init-cgroup", "image init": "init-executable", "unknown exit": "collector", "malformed output": "digest",
	} {
		t.Run(scenario, func(t *testing.T) {
			spec, root := providerFixture(t)
			meta := string(readNamespaceFile(t, root+"/metadata"))
			switch scenario {
			case "raw flag":
				meta = strings.Replace(meta, ",rprivate,tmpcopyup", "", 1)
			case "extra option":
				meta = strings.Replace(meta, "tmpcopyup", "tmpcopyup,PRIVATE", 1)
			case "duplicate":
				meta = strings.Replace(meta, "tmpcopyup", "tmpcopyup,tmpcopyup", 1)
			case "extra tmpfs":
				meta = strings.Replace(meta, `"tmpfs":{`, `"tmpfs":{"/PRIVATE":"rw",`, 1)
			case "inspect":
				meta = "PRIVATE SENTINEL"
			case "hidden init":
				if err := os.Remove(root + "/proc/10/exe"); err != nil {
					t.Fatal(err)
				}
			case "image init":
				// A wrapper ahead of the pinned runtime is not its PID 1.
				write(t, root+"/tini", "", 0700)
				if err := os.Rename(root+"/tini", root+"/proc/10/exe"); err != nil {
					t.Fatal(err)
				}
			case "init scope":
				write(t, root+"/proc/10/cgroup", "0::/PRIVATE\n", 0600)
			case "unknown exit", "malformed output":
				script := "#!/bin/sh\necho PRIVATE\necho PRIVATE >&2\n"
				if scenario == "unknown exit" {
					script += "exit 125\n"
				}
				write(t, root+"/perl", script, 0700)
			}
			write(t, root+"/metadata", meta, 0600)
			got, err := CaptureProvider(t.Context(), spec)
			if got != (ProviderProof{}) || !errors.Is(err, errProviderProof) || err.Error() != reason {
				t.Fatalf("got %v, want fixed reason %s", err, reason)
			}
		})
	}
}

func TestVibeProviderCaptureRequiresExactReadOnlyMounts(t *testing.T) {
	spec, root := providerFixture(t)
	delete(spec.ReadOnlyBinds, box.AgyBinary)
	delete(spec.ReadOnlyBinds, provider.TokenPath)
	spec.ReadOnlyBinds[box.VibeDir] = root + "/vibe"
	spec.ReadOnlyBinds[provider.VibeEnv] = root + "/account/.env"
	spec.ReadOnlyBinds[provider.VibeAuth] = root + "/account/auth_mechanism.json"
	if err := os.Mkdir(root+"/vibe", 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROCESSES", "failure") // no AGY legacy-process exemption applies here
	var meta map[string]any
	if err := json.Unmarshal(readNamespaceFile(t, root+"/metadata"), &meta); err != nil {
		t.Fatal(err)
	}
	var mounts [][]any
	for dest, src := range spec.ReadOnlyBinds {
		mounts = append(mounts, []any{"bind", src, dest, false})
	}
	meta["mounts"] = mounts
	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root+"/metadata", string(encoded), 0600)
	if proof, err := CaptureProvider(t.Context(), spec); err != nil || proof == (ProviderProof{}) {
		t.Fatalf("fresh Vibe capture: %v", err)
	}
	for _, change := range [][2]string{{provider.VibeAuth, provider.TokenPath}, {",false]", ",true]"}, {":none:0", ":host:0"}, {`"mounts":[`, `"mounts":[["bind","/box","/box",false],`}} {
		write(t, root+"/metadata", strings.Replace(string(encoded), change[0], change[1], 1), 0600)
		if _, err := CaptureProvider(t.Context(), spec); !errors.Is(err, errProviderProof) {
			t.Fatalf("unsafe metadata accepted: %v", change)
		}
	}
	delete(spec.ReadOnlyBinds, provider.VibeEnv)
	if _, err := CaptureProvider(t.Context(), spec); err != captureFailure("launch-spec") {
		t.Fatalf("missing env: %v", err)
	}
}

func TestVibeMountsNeverReachCompute(t *testing.T) {
	h := newTestHost(t, &runner{})
	layout := box.Layout{HostData: h.dataDir}
	for _, m := range []box.Mount{
		{HostPath: layout.HostVibeToken("fixture") + "/.env", BoxPath: "/box/other"},
		{HostPath: layout.HostVibeRelease(), BoxPath: "/box/other"},
		{HostPath: h.dataDir, BoxPath: "/box/other"},
		{HostPath: "/other", BoxPath: box.VibeBinary},
		{HostPath: "/other", BoxPath: provider.VibeAuth},
	} {
		mounts := []box.Mount{m}
		if _, err := h.containerCommand(t.Context(), box.ContainerSpec{Mounts: mounts}); !errors.Is(err, errUnproven) {
			t.Fatalf("session: %v", err)
		}
		if err := h.StartRun(t.Context(), box.RunContainer{ID: "run", Image: "image", Command: []string{"true"}, Mounts: mounts}); !errors.Is(err, errUnproven) {
			t.Fatalf("hook: %v", err)
		}
	}
}

func TestProviderRecaptureAfterEngineReplacement(t *testing.T) {
	spec, root := providerFixture(t)
	original, err := CaptureProvider(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// PID 1 and its read-only bind retain the old inode across atomic deploys.
	write(t, root+"/new", "new binary", 0700)
	if err := os.Rename(root+"/new", root+"/runtime"); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureProvider(t.Context(), spec); err == nil {
		t.Fatal("fresh launch accepted the old executable")
	}
	if proof, err := RecaptureProvider(t.Context(), spec); err != nil || proof != original {
		t.Fatalf("surviving runtime: %v", err)
	}
	if err := os.Rename(root+"/runtime", root+"/proc/10/exe"); err != nil {
		t.Fatal(err)
	}
	if _, err := RecaptureProvider(t.Context(), spec); err == nil {
		t.Fatal("accepted PID 1 outside the original bind")
	}
}
