package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestExecOnlyRejectsBoxCommandsAndPlacement(t *testing.T) {
	ctx := t.Context()
	st := &admissionStore{admission: box.AgyAdmission{Registration: 1, Destination: "ssh://exec", ExecOnly: true}}
	h, err := podman.New("ssh://exec", t.TempDir(), "exec", &inventoryRunner{}, "/data")
	if err != nil {
		t.Fatal(err)
	}
	h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
		return st.AgyAdmission(ctx, "exec", mutate)
	})
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{"exec": h}}
	for _, cutover := range []string{"", "held"} {
		st.admission.Cutover = cutover
		if _, err := b.AgyPlaceable(ctx, "exec"); !errors.Is(err, box.ErrExecOnly) {
			t.Fatal("placement", err)
		}
		if _, err := b.ExecArgv(ctx, "exec", "box_1", "true"); !errors.Is(err, box.ErrExecOnly) {
			t.Fatal("box exec", err)
		}
		if _, err := b.TerminalArgv(ctx, "exec", "box_1"); !errors.Is(err, box.ErrExecOnly) {
			t.Fatal("box terminal", err)
		}
		if _, err := b.TerminalArgv(ctx, "exec", ""); err != nil {
			t.Fatal("host shell", err)
		}
	}
}

func TestExecOnlySetupReservations(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var commands []string
	b := &Boxes{Store: st, Context: ctx, Runtime: t.TempDir(), Layout: box.Layout{HostData: t.TempDir()}, hostRunner: recordTransport{&commands}}
	release, err := b.beginHostSetup(ctx, "exec", "user@exec", true, false)
	if err != nil {
		t.Fatal(err)
	}
	refuse := func() {
		t.Helper()
		for _, req := range []contract.HostAddRequest{{Name: "exec", SSH: "user@other"}, {Name: "other", SSH: "user@exec"}} {
			if _, err := b.AddHost(ctx, req); err == nil {
				t.Fatal("duplicate setup allowed")
			}
		}
		if _, _, err := b.joinHost(ctx, "node", "user@exec"); err == nil {
			t.Fatal("duplicate pool route allowed")
		}
		if len(commands) != 0 {
			t.Fatal("conflicting route was probed before registration")
		}
	}
	refuse()
	if err := st.AddHost(ctx, box.Host{Name: "exec", SSH: "user@exec", State: box.HostReady, NoAgents: true, ExecOnly: true}); err != nil {
		t.Fatal(err)
	}
	release()
	refuse()
	if err := st.RemoveHost(ctx, "exec"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.AddHost(ctx, contract.HostAddRequest{Name: "new", SSH: "user@exec"}); err == nil || len(commands) != 0 {
		t.Fatal("retired exec-only route reached bare compute setup")
	}
	if len(b.settingUp) != 0 {
		t.Fatal("failed setup leaked its lease")
	}
}

func TestEngineMachineIdentityRejectsReservedZero(t *testing.T) {
	b := &Boxes{machineIDFile: filepath.Join(t.TempDir(), "machine-id")}
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("0", 32)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var commands []string
	h, err := podman.New("user@host", t.TempDir(), "host", recordTransport{&commands}, "/data")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.engineHost(t.Context(), h); err == nil || len(commands) != 0 {
		t.Fatal("accepted an invalid local identity")
	}
}

// The mux selects by socket path, not the destination argument. An old full
// host argv may still be waiting to start when its name is re-registered.
func TestExecOnlySocketCannotInheritCompute(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	socket := func(h *podman.Host) string {
		t.Helper()
		args := h.TerminalArgv("")
		i := slices.Index(args, "-S")
		if i < 0 {
			t.Fatal("missing mux socket")
		}
		return args[i+1]
	}
	restored := func(ssh string, only bool) string {
		t.Helper()
		b := &Boxes{Store: restoreStore{hosts: []box.Host{{Name: "same", SSH: ssh, ExecOnly: only}}}, Runtime: dir, Layout: box.Layout{HostData: "/data"}, Context: ctx, heartbeatTicks: make(chan time.Time)}
		h, err := b.host(ctx, "same")
		if err != nil {
			t.Fatal(err)
		}
		return socket(h)
	}
	full := restored("user@one", false)
	if filepath.Base(full) != "same" {
		t.Fatal("changed compute socket")
	}
	var commands []string
	var added box.Host
	b := &Boxes{Store: recordHostStore{added: &added}, Runtime: dir, Layout: box.Layout{HostData: "/data"}, Context: ctx, hostRunner: recordTransport{&commands}, heartbeatTicks: make(chan time.Time), machineIDFile: filepath.Join(t.TempDir(), "machine-id")}
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("f", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := b.AddHost(ctx, contract.HostAddRequest{Name: "same", SSH: "user@two", Agents: &off, CI: &off}); err != nil {
		t.Fatal(err)
	}
	only := socket(b.hosts["same"])
	if only == full || hostNamePattern.MatchString(filepath.Base(only)) {
		t.Fatal("a delayed compute command could select the exec-only master")
	}
	if only != restored("user@two", true) || only == restored("user@three", true) {
		t.Fatal("exec-only socket is not stable per route")
	}
}
