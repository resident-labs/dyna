package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

type beforeCutoverStore struct{ boxStore }

func (beforeCutoverStore) CheckBoxAccess(context.Context, contract.HostName, contract.BoxID) error {
	return nil
}

func (beforeCutoverStore) BoxCutover(context.Context) (string, func(), error) {
	return "", func() {}, nil
}

// openRegistration is what a ledger with one open registration for each of hosts admits on host name before any cutover.
func openRegistration(hosts []box.Host, name contract.HostName) (box.AgyAdmission, func(), error) {
	for i, h := range hosts {
		if h.Name == name {
			return box.AgyAdmission{Registration: int64(i + 1), Destination: h.SSH}, func() {}, nil
		}
	}
	return box.AgyAdmission{}, nil, store.ErrNotFound
}

// A box of an agy profile mounts the host's agy program and sign-in until the Antigravity cutover begins, and never after.
func TestLegacyAgyMountsEndAtTheCutover(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(`{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"},
  "gem": {"provider": "google", "model": "gemini-3.8-flash", "allowedModels": ["gemini-3.8-flash"], "thinking": "low", "harness": "agy"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddHost(ctx, box.Host{Name: "host", SSH: "ssh://host", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	b := &Boxes{Store: st, Pressure: engine.New(st, nil, profiles, time.Now)}
	probe := &inventoryRunner{}
	h, err := podman.New("ssh://host", t.TempDir(), "host", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	admit := func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
		return st.AgyAdmission(ctx, "host", mutate)
	}
	h.SetAgyAdmission(admit)
	if _, err := h.MachineID(ctx); err != nil {
		t.Fatal(err)
	}
	agy, err := b.boxLaunch(ctx, h, "gem")
	if err != nil || !agy.legacyAgy {
		t.Fatal(agy, err)
	}
	if _, err := st.PlanAgyCutover(ctx, nil); !errors.Is(err, store.ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), "a box is starting") {
		t.Fatal("cutover raced an in-flight legacy launch", err)
	}
	agy.release()
	pi, err := b.boxLaunch(ctx, h, "opus")
	if err != nil || pi.legacyAgy {
		t.Fatal(pi, err)
	}
	pi.release()
	held := storetest.BeginAgyCutover(t, st)
	probe.cutover = held.ID
	launch, err := b.boxLaunch(ctx, h, "gem")
	if err != nil || launch.legacyAgy {
		t.Fatal(launch, err)
	}
	launch.release()
	// A late host cannot inherit an earlier driver's receipt, even when the
	// host name is reused. A failed local probe need not stop the clean one.
	late, err := podman.New("ssh://host", t.TempDir(), "host", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	late.SetAgyAdmission(admit)
	probe.state = 35
	if _, err := late.MachineID(ctx); err == nil {
		t.Fatal("proved a contaminated master")
	}
	if _, err := b.boxLaunch(ctx, late, "opus"); err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Fatal(err)
	}
	clean, err := b.boxLaunch(ctx, h, "opus")
	if err != nil {
		t.Fatal(err)
	}
	clean.release()
	probe.state = 0
	recovered, err := b.boxLaunch(ctx, late, "opus")
	if err != nil {
		t.Fatal(err)
	}
	recovered.release()
	if cutover, _, err := st.AgyCutover(ctx); err != nil || cutover.Verified {
		t.Fatal("local proof promoted global cutover", cutover, err)
	}
}

type launchStore struct {
	closingStore
	st *store.Store
}

func (s launchStore) BoxCutover(ctx context.Context) (string, func(), error) {
	return s.st.BoxCutover(ctx)
}
func (s launchStore) Session(context.Context, contract.SessionID) (store.Session, error) {
	return store.Session{ID: "ses", Profile: "opus"}, nil
}

// Run the production namespace and startup commands against scripted Podman.
// The inventory may have been clean before a stopped container was restored.
func TestWarmStartRechecksTheContainerAfterAgyCutover(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddHost(ctx, box.Host{Name: "host", SSH: "ssh://host", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	held := storetest.BeginAgyCutover(t, st)
	root := t.TempDir()
	t.Setenv("ROOT", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for path, script := range map[string]string{"systemctl": "exit 0", "pgrep": "exit 1", "podman": `set -eu
case "$1 $2" in
 'container exists') exit 0;;
 'ps -aq') echo full-id;;
 'container inspect')
  if [[ ${!#} == box_1 ]]; then
   case $SCENARIO in
    bind) echo /opt/agy/account;;
    source) echo "$ROOT/agy/accounts/main";;
    failed) exit 125;;
    state) mkdir -p "$ROOT/volumes/dyna-box-box_1/_data/state/agy";;
   esac
  fi
  echo /box;;
 'volume ls') if [[ $6 != label=* ]]; then echo dyna-box-box_1; fi;;
 'volume inspect') echo "local 0 $ROOT/volumes/dyna-box-box_1/_data";;
 'info --format') echo "$ROOT/volumes";;
 'unshare perl') shift; exec "$@";;
 '--cgroup-manager=systemd start') echo "$3" >> "$ROOT/started";;
 *) exit 125;;
esac`} {
		if err := os.WriteFile(root+"/"+path, []byte("#!/bin/bash\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"locks", "volumes/dyna-box-box_1/_data"} {
		if err := os.MkdirAll(root+"/"+dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, ext := range []string{".epoch", ".lock", ".rotate"} {
		if err := os.WriteFile(root+"/locks/box-box_1"+ext, []byte("1\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []contract.BoxState{contract.BoxStopped, contract.BoxClosing} {
		h, err := podman.New("ssh://host", t.TempDir(), "host", &inventoryRunner{native: true, cutover: held.ID}, root)
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return st.AgyAdmission(ctx, "host", mutate)
		})
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		b := &Boxes{Store: launchStore{closingStore{state: state}, st}, Layout: box.Layout{HostData: root}, hosts: map[contract.HostName]*podman.Host{"host": h}, restored: map[contract.HostName]bool{"host": true}, installed: map[contract.HostName]bool{"host": true}}
		b.binOnce.Do(func() { b.binSum = stagePinnedFixture(t, b.Layout.HostBin(), []byte("fake")) })
		for _, scenario := range []string{"bind", "source", "failed", "state", "clean"} {
			t.Setenv("SCENARIO", scenario)
			err := b.Start(ctx, "box_1")
			ran, readErr := os.ReadFile(root + "/started")
			if scenario == "clean" {
				if err != nil || string(ran) != "box_1\n" {
					t.Fatalf("%s/%s: %v %s", state, scenario, err, ran)
				}
				if err := os.Remove(root + "/started"); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "quarantined") && !strings.Contains(err.Error(), "legacy agy") || !os.IsNotExist(readErr) {
				t.Fatalf("%s/%s: err=%v, start=%s", state, scenario, err, ran)
			}
			if scenario == "state" {
				if err := os.Remove(root + "/volumes/dyna-box-box_1/_data/state/agy"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

type admissionStore struct {
	boxStore
	admission box.AgyAdmission
}

func (s *admissionStore) AgyAdmission(context.Context, contract.HostName, bool) (box.AgyAdmission, func(), error) {
	return s.admission, func() {}, nil
}

// Nothing runs in a workspace the store retains. Once the Antigravity cutover began, placement and box commands wait for
// the host's SSH master to be proven; a host shell is unchanged.
func TestHeldHostsWaitForProof(t *testing.T) {
	ctx := t.Context()
	st := &admissionStore{admission: box.AgyAdmission{Registration: 1, Destination: "ssh://host", Retained: []box.RetainedNamespace{{Box: "box_r"}}}}
	h, err := podman.New("ssh://host", t.TempDir(), "host", &inventoryRunner{cutover: "held"}, "/data")
	if err != nil {
		t.Fatal(err)
	}
	h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
		return st.AgyAdmission(ctx, "host", mutate)
	})
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{"host": h}}
	if err := h.RequireAgyRetired(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if health := b.HostHealth("host"); health == contract.HostDegraded {
		t.Fatal("a host was degraded before the cutover")
	}
	if _, err := b.ExecArgv(ctx, "host", "box_1", "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ExecArgv(ctx, "host", "box_r", "true"); !errors.Is(err, box.ErrRetained) {
		t.Fatalf("a command reached a retained workspace: %v", err)
	}
	if _, err := b.TerminalArgv(ctx, "host", "box_r"); !errors.Is(err, box.ErrRetained) {
		t.Fatalf("a terminal reached a retained workspace: %v", err)
	}
	st.admission.Cutover = "held"
	if b.HostHealth("host") != contract.HostDegraded {
		t.Fatal("stale health before first held beat")
	}
	delete(b.hosts, "host")
	if b.HostHealth("host") != contract.HostDegraded {
		t.Fatal("missing driver placed work")
	}
	b.hosts["host"] = h
	if err := h.RequireAgyRetired(ctx, "held"); err == nil {
		t.Fatal("a host with no live master was proven")
	}
	if health := b.HostHealth("host"); health != contract.HostDegraded {
		t.Fatalf("an unproven host is %q for placement", health)
	}
	if _, err := b.ExecArgv(ctx, "host", "box_1", "true"); err == nil || !strings.Contains(err.Error(), "held until its connection is proven") {
		t.Fatalf("a command ran on an unproven host: %v", err)
	}
	if _, err := b.TerminalArgv(ctx, "host", "box_1"); err == nil {
		t.Fatal("a terminal opened on an unproven host")
	}
	if _, err := b.TerminalArgv(ctx, "host", ""); err != nil {
		t.Fatalf("the host shell changed: %v", err)
	}
	// The engine's own machine is never placed on from a standing proof, and its commands need a fresh one.
	if _, err := h.MachineID(ctx); err != nil || b.HostHealth("host") == contract.HostDegraded {
		t.Fatal("ordinary remote did not gain proof", err)
	}
	st.admission.Engine = true
	if health := b.HostHealth("host"); health != contract.HostDegraded {
		t.Fatalf("the engine's machine is %q for placement", health)
	}
	if _, err := b.ExecArgv(ctx, "host", "box_1", "true"); err == nil {
		t.Fatal("a command ran on the engine's machine with no fresh proof")
	}
}
