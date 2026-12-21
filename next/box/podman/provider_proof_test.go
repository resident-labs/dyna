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
if [[ ${PROOF_BUSY:-} == "$1 $2" ]]; then echo PRIVATE >&2; exit 125; fi
case "$1 $2" in
 'info --format') printf '["%s/graph","%s/volumes"]\n' "$PROOF_ROOT" "$PROOF_ROOT";;
 'container inspect') [[ $3 == --format && $4 != *'.Config.Env'* && $5 == -- && $6 == "$PROOF_ID" ]]; cat "$PROOF_ROOT/metadata";;
 *) exit 99;;
esac`, 0700)
	write(t, root+"/pgrep", "#!/bin/sh\nexit 2\n", 0700) // Never inventory host processes.
	spec := ProviderSpec{Scratch: root + "/scratch", ID: strings.Repeat("1", 64), Name: "dyna-provider-fixture", ActivationLabel: strings.Repeat("a", 64), ReadOnlyBinds: map[string]string{
		"/opt/dyna/runtime": root + "/runtime", box.AgyBinary: root + "/program", provider.EgressDir: root + "/egress", provider.TokenPath: root + "/NEVER_READ_THIS_PATH",
	}}
	t.Setenv("PROOF_ID", spec.ID)
	mounts := [][]any{{"bind", spec.Scratch, provider.ScratchDir, true}}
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
	dir := root + "/proc/10"
	if err := os.Mkdir(spec.Scratch, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir+"/root", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(spec.Scratch, dir+"/root"+provider.ScratchDir); err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/stat", fmt.Sprintf("10 (fake worker) S 9 %s 1000\n", strings.Repeat("0 ", 17)), 0600)
	write(t, dir+"/cgroup", "0::/user.slice/libpod-"+spec.ID+".scope\n", 0600)
	write(t, dir+"/status", "NoNewPrivs:\t1\nCapEff:\t0000000000000000\nNSpid:\t10\t1\n", 0600)
	if err := os.Symlink(root+"/runtime", dir+"/exe"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"pid", "net", "mnt", "ipc", "uts", "cgroup", "user"} {
		for path, id := range map[string]string{dir: "2", root + "/proc/self": "1"} {
			if err := os.MkdirAll(path+"/ns", 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(kind+":["+id+"]", path+"/ns/"+kind); err != nil {
				t.Fatal(err)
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
	write(t, root+"/proc/10/stat", fmt.Sprintf("10 (runtime) S 9 %s 1001\n", strings.Repeat("0 ", 17)), 0600)
	if next, err := CaptureProvider(t.Context(), spec); err != nil || first == next {
		t.Fatalf("PID reuse inherited proof: %v", err)
	}
}

func TestProviderCaptureDistinguishesFailedQueriesFromInvalidSamples(t *testing.T) {
	for _, command := range []string{"info --format", "container inspect"} {
		t.Run(command, func(t *testing.T) {
			spec, root := providerFixture(t)
			t.Setenv("PROOF_BUSY", command)
			if _, err := CaptureProvider(t.Context(), spec); err != ErrProviderQuery {
				t.Fatalf("failed query: %v", err)
			}
			t.Setenv("PROOF_BUSY", "")
			if command == "info --format" {
				write(t, root+"/podman", "#!/bin/sh\necho PRIVATE\n", 0700)
			} else {
				write(t, root+"/metadata", "PRIVATE", 0600)
			}
			if _, err := CaptureProvider(t.Context(), spec); err == nil || errors.Is(err, ErrProviderQuery) {
				t.Fatalf("malformed response was not a proof failure: %v", err)
			}
		})
	}
}

func TestProviderCaptureRejectsUnownedOrUncertain(t *testing.T) {
	for _, scenario := range []string{"copy", "wrong label", "extra bind", "other token", "other scratch", "scratch read-only", "scratch shadowed", "rw", "isolation", "namespace", "stopped"} {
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
			case "other scratch":
				spec.Scratch = root + "/other"
			case "scratch read-only":
				meta = strings.Replace(meta, `,true]`, `,false]`, 1)
			case "scratch shadowed":
				if err := os.Rename(spec.Scratch, root+"/old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(spec.Scratch, 0700); err != nil {
					t.Fatal(err)
				}
				path := root + "/proc/10/root" + provider.ScratchDir
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(root+"/old", path); err != nil {
					t.Fatal(err)
				}
			case "rw":
				meta = strings.Replace(meta, `,false]`, `,true]`, 1)
			case "isolation":
				meta = strings.Replace(meta, ":none:0", ":host:0", 1)
			case "namespace":
				if err := os.Rename(root+"/proc/self/ns/pid", root+"/proc/10/ns/pid"); err != nil {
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
	var meta map[string]any
	if err := json.Unmarshal(readNamespaceFile(t, root+"/metadata"), &meta); err != nil {
		t.Fatal(err)
	}
	mounts := [][]any{{"bind", spec.Scratch, provider.ScratchDir, true}}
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

func TestProviderMountsNeverReachCompute(t *testing.T) {
	h := newTestHost(t, &runner{})
	layout := box.Layout{HostData: h.dataDir}
	for _, m := range []box.Mount{
		{HostPath: layout.ProviderScratch() + "/private", BoxPath: "/box/other"},
		{HostPath: layout.HostAgyToken("fixture"), BoxPath: "/box/other"},
		{HostPath: layout.HostAgyBinary(), BoxPath: "/box/other"},
		{HostPath: "/other", BoxPath: box.AgyBinary},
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
