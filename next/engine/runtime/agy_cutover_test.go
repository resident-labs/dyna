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
	h, err := podman.New("host", t.TempDir(), "host", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	agy, err := b.boxLaunch(ctx, h, "gem")
	if err != nil || !agy.legacyAgy {
		t.Fatal(agy, err)
	}
	if _, err := st.BeginAgyCutover(ctx, nil, time.Now()); !errors.Is(err, store.ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), "a box is starting") {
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
	late, err := podman.New("replacement", t.TempDir(), "host", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	probe.state = 35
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
	storetest.BeginAgyCutover(t, st)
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
 'volume ls') echo dyna-box-box_1;;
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
		h, err := podman.New("host", t.TempDir(), "host", &nativePinnedRunner{}, root)
		if err != nil {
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
			} else if err == nil || !strings.Contains(err.Error(), "legacy agy") || !os.IsNotExist(readErr) {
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
