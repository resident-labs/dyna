package podman

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestAgyProofPinnedToOneMaster(t *testing.T) {
	ctx := t.Context()
	r := &runner{dead: true, body: "root /volumes\ncomplete held\n"}
	h := newTestHost(t, r)
	a := box.AgyAdmission{Registration: 2, Destination: "user@host", Cutover: "held"}
	held, mutations := 0, 0
	h.SetAgyAdmission(func(_ context.Context, mutate bool) (box.AgyAdmission, func(), error) {
		held++
		if mutate {
			mutations++
		}
		return a, func() { held-- }, nil
	})
	f := box.Forward{Box: "box_1", HostPath: "/remote/sock/box_1/engine.sock", EnginePath: "/local/s"}
	if h.AgyProven(a) {
		t.Fatal("host placed before proof")
	}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	if held != 0 || mutations != 1 || !h.AgyProven(a) {
		t.Fatalf("admission: %d %d %v", held, mutations, h.AgyProven(a))
	}
	delayed := h.ExecArgv("box_1", "cat")
	terminal := h.TerminalArgv("box_1")
	socket := delayed[slices.Index(delayed, "-S")+1]
	if socket == h.socket || !slices.Contains(terminal, socket) || !slices.Contains(delayed, "ProxyCommand=false") || !slices.Contains(terminal, "ProxyCommand=false") {
		t.Fatal("exec may follow a moved registration")
	}
	for _, op := range []string{"cancel", "forward"} {
		i := slices.IndexFunc(r.calls, func(args []string) bool { return slices.Contains(args, op) })
		if i < 0 || !slices.Contains(r.calls[i], socket) || !slices.Contains(r.calls[i], "ProxyCommand=false") {
			t.Fatalf("%s escaped the proven master", op)
		}
	}
	if slices.Contains(h.TerminalArgv(""), socket) {
		t.Fatal("ordinary host terminal changed")
	}
	if _, err := os.Stat(socket); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	if err := h.RemoveBox(ctx, "box_1", 4, true, ""); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || !slices.Contains(r.calls[0], socket) || !slices.Contains(r.calls[0], "ProxyCommand=false") {
		t.Fatal("deletion escaped to a direct connection")
	}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	r.dead = true
	r.status = 35
	if _, err := h.run(ctx, "heartbeat"); err == nil || h.AgyProven(a) {
		t.Fatal("accepted an unproven replacement master")
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatal("an old argv still has a live path")
	}
	for _, args := range r.calls {
		if slices.Contains(args, "forward") || strings.Contains(args[len(args)-1], "'heartbeat'") {
			t.Fatal("acted before reproof")
		}
	}
	r.status = 0
	if _, err := h.run(ctx, "heartbeat"); err != nil || !h.AgyProven(a) {
		t.Fatalf("failed to recover: %v", err)
	}
	if slices.Contains(h.ExecArgv("box_1", "cat"), socket) {
		t.Fatal("old argv followed the replacement master")
	}
	a.Registration++
	if _, err := h.run(ctx, "heartbeat"); !errors.Is(err, errUnproven) || h.AgyProven(a) {
		t.Fatal("driver admitted a re-registration")
	}
	if held != 0 {
		t.Fatal("leaked an admission lease")
	}
}

func TestAgyAdmissionProtectsWholeGeneration(t *testing.T) {
	ctx := t.Context()
	body := "root /volumes\nvolume box_1 dyna-box-box_1 4 1:2:1:3:10\ncomplete held\n"
	r := &runner{dead: true, body: body}
	h := newTestHost(t, r)
	observed, err := retainedNamespaces([]byte(body), h.dataDir, "held", box.AgyWorkspaces{})
	if err != nil {
		t.Fatal(err)
	}
	a := box.AgyAdmission{Registration: 1, Destination: h.destination, Cutover: "held", Retained: observed}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
	f := box.Forward{Box: "box_1", HostPath: "/remote/sock/box_1/engine.sock", EnginePath: "/local/s"}
	h.forwards[f] = struct{}{}
	if _, err := h.run(ctx, "heartbeat"); err != nil {
		t.Fatal(err)
	}
	if _, bound := h.forwards[f]; bound {
		t.Fatal("remembered a retained forward")
	}
	for _, args := range r.calls {
		if slices.Contains(args, "forward") {
			t.Fatal("bound a retained forward")
		}
	}
	r.calls = nil
	for _, err := range []error{
		h.AddForward(ctx, f), h.RemoveForward(ctx, f), h.StopBox(ctx, f.Box, 4), h.RetainBox(ctx, h.destination, f.Box), h.RemoveBox(ctx, f.Box, 4, false, ""), h.RemoveBox(ctx, f.Box, 4, true, ""), h.StartContainer(ctx, f.Box), h.StartRetiredContainer(ctx, f.Box), h.StartSidecars(ctx, f.Box), h.CreateBox(ctx, box.ContainerSpec{Box: f.Box}, nil, true),
	} {
		if !errors.Is(err, box.ErrRetained) {
			t.Fatalf("retained: %v", err)
		}
	}
	if len(r.calls) != 0 || !h.AgyProven(a) {
		t.Fatal("a known retention reached SSH or quarantined clean work")
	}
	if err := h.StartSidecars(ctx, "box_2"); err == nil {
		t.Fatal("unparseable sidecar list was accepted")
	}
	r.status = 252
	r.calls = nil
	if err := h.RemoveBox(ctx, "box_2", 1, true, ""); err == nil || len(r.calls) != 1 {
		t.Fatal("uncertain namespace triggered recovery")
	}
	r.status = 0
	a.Retained[0].Epoch++
	if _, err := h.run(ctx, "heartbeat"); !errors.Is(err, errUnproven) || h.AgyProven(a) {
		t.Fatal("changed generation was admitted")
	}
	a.Retained = nil
	if _, err := h.run(ctx, "heartbeat"); !errors.Is(err, errUnproven) || h.AgyProven(a) {
		t.Fatal("unreserved generation was admitted")
	}
}

func TestAgyPhysicalGuardPrecedesEpoch(t *testing.T) {
	for _, scenario := range []string{"state", "compose state", "stale bind", "prune alias", "clean"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'volume ls')
  if [[ $6 == label=* ]]; then
   if [[ $SCENARIO == 'prune alias' ]]; then echo dyna-box-box_2; fi
  else echo dyna-box-box_1; fi
  echo dyna-box-box_1-db;;
 'volume inspect') echo "local 0 $ROOT/volumes/$5/_data";;
 'unshare perl') shift; exec "$@";;
 'ps -aq') echo side;;
 'container inspect') if [[ $SCENARIO == 'stale bind' ]]; then echo /opt/agy/account; fi;;
 'container exists') exit 1;;
 *) exit 125;;
esac`, 0700)
			write(t, root+"/locks/box-box_1.epoch", "4\n", 0600)
			for _, suffix := range []string{"", "-db"} {
				dir := root + "/volumes/dyna-box-box_1" + suffix + "/_data"
				write(t, dir+"/keep", "work", 0600)
				if suffix == "" && scenario == "state" || suffix != "" && scenario == "compose state" {
					write(t, dir+"/state/agy/keep", "private", 0600)
				}
			}
			out, err := shell(t, nil, guardedNamespaceScript, root, "box_1", "launch", "--expect-epoch", "4", "echo", "ran")
			epoch, _ := os.ReadFile(root + "/locks/box-box_1.epoch")
			if scenario == "clean" {
				if err != nil || string(epoch) != "5\n" || string(out) != "ran\n" {
					t.Fatalf("clean: %q,%q,%v", out, epoch, err)
				}
			} else if err == nil || len(out) > 0 || string(epoch) != "4\n" {
				t.Fatalf("unsafe: %q,%q,%v", out, epoch, err)
			}
		})
	}
}

type movedMaster struct {
	runner
	stable  string
	control string
}

func (r *movedMaster) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	out, err := r.runner.Run(ctx, in, args...)
	swap := strings.HasSuffix(args[len(args)-1], "'read'") || strings.Contains(args[len(args)-1], "dyna-agy-retained")
	if r.control != "" {
		swap = slices.Contains(args, r.control)
	}
	if err == nil && swap {
		if err = os.Remove(r.stable); err == nil {
			err = os.WriteFile(r.stable, []byte("replacement"), 0600)
		}
	}
	return out, err
}

func TestRetainBoxBeforeCutoverNeverFollowsAnotherMaster(t *testing.T) {
	r := &movedMaster{}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) {
		return box.AgyAdmission{Destination: h.destination, Registration: 1}, func() {}, nil
	})
	h.restored = true
	r.stable = h.socket
	if err := h.RetainBox(t.Context(), h.destination, "box_1"); !errors.Is(err, errUnproven) || len(r.calls) != 0 {
		t.Fatal("missing socket must fail closed")
	}
	write(t, h.socket, "original", 0600)
	if err := h.RetainBox(t.Context(), h.destination, "box_1"); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
		t.Fatalf("stop followed a changed socket: %v, %d calls", err, len(r.calls))
	}
	ssh := r.calls[0]
	pinned := ssh[slices.Index(ssh, "-S")+1]
	if pinned == h.socket || !slices.Contains(ssh, "ProxyCommand=false") {
		t.Fatal("read did not use a pinned master")
	}
	if _, err := os.Lstat(pinned); !os.IsNotExist(err) {
		t.Fatal("retention pin leaked")
	}
}

func TestAgyForwardNeverFollowsReplacement(t *testing.T) {
	for _, op := range []string{"cancel", "forward"} {
		t.Run(op, func(t *testing.T) {
			r := &movedMaster{runner: runner{dead: true, body: "root /volumes\ncomplete held\n"}, control: op}
			h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			r.stable = h.socket
			a := box.AgyAdmission{Registration: 2, Destination: h.destination, Cutover: "held"}
			h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
			f := box.Forward{Box: "box_1", HostPath: "/remote/sock/box_1/engine.sock", EnginePath: "/local/s"}
			if err := h.AddForward(t.Context(), f); !errors.Is(err, errUnproven) || h.AgyProven(a) {
				t.Fatalf("accepted master replaced during %s: %v", op, err)
			}
			last := r.calls[len(r.calls)-1]
			if !slices.Contains(last, op) || slices.Contains(last, h.socket) || !slices.Contains(last, "ProxyCommand=false") {
				t.Fatalf("continued on a changed master after %s", op)
			}
			if _, err := os.Lstat(last[slices.Index(last, "-S")+1]); !os.IsNotExist(err) {
				t.Fatal("stale pin survived master change")
			}
			if err := h.control(t.Context(), "check"); err != nil || !slices.Contains(r.calls[len(r.calls)-1], h.socket) {
				t.Fatal("lifecycle check lost the primary path")
			}
		})
	}
}

func TestNoLegacyMountsBeforeCutover(t *testing.T) {
	h := newTestHost(t, &runner{})
	for _, mount := range []box.Mount{
		{HostPath: h.dataDir + "/agy/accounts/main", BoxPath: "/elsewhere"},
		{HostPath: "/elsewhere", BoxPath: box.AgyBinary},
		{HostPath: "/elsewhere", BoxPath: contract.AgyGeminiDir},
		{HostPath: "/elsewhere", BoxPath: contract.AgyStateDir},
	} {
		if _, err := h.containerCommand(t.Context(), box.ContainerSpec{Box: "box_1", Mounts: []box.Mount{mount}}); !errors.Is(err, errUnproven) {
			t.Fatalf("mount %v: %v", mount, err)
		}
	}
}

func TestOldRunningBoxAccess(t *testing.T) {
	h := newTestHost(t, &runner{})
	tools := fakeTools(t, map[string]string{"podman": `case "$1" in
 container) cat >/dev/null; [ "$BIND" != error ] || exit 125; echo "$BIND";;
 exec) echo "$*"; cat;;
 *) exit 1;;
esac`})
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	for _, argv := range [][]string{h.TerminalArgv("box_1"), h.ExecArgv("box_1", "dyna", "computer", "stream")} {
		command := argv[len(argv)-1]
		for _, bind := range []string{box.AgyBinary, contract.AgyGeminiDir, "S" + h.dataDir + "/agy/accounts/main", "S" + h.dataDir, "S/", "error", "/box"} {
			t.Setenv("BIND", bind)
			out, err := shell(t, []byte("input"), command)
			if bind == "/box" {
				if err != nil || !strings.HasPrefix(string(out), "exec -i") || !strings.HasSuffix(string(out), "\ninput") {
					t.Fatalf("clean exec: %q %v", out, err)
				}
			} else if err == nil || len(out) > 0 {
				t.Fatalf("bind %s: %q %v", bind, out, err)
			}
		}
	}
}

func TestIsolatedStopAcrossIdentification(t *testing.T) {
	ctx := t.Context()
	r := &runner{dead: true}
	h := newTestHost(t, r)
	a := box.AgyAdmission{Registration: 1, Destination: h.destination, Cutover: "active", Isolated: true, Engine: true}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
	h.SetProviderProof(func(context.Context, box.AgyAdmission) (ProviderProof, func() error, error) {
		return ProviderProof{}, func() error { return nil }, nil
	})
	if _, err := h.run(ctx, "heartbeat"); err != nil {
		t.Fatal(err)
	}
	epoch, err := h.BoxEpoch(ctx, "box_A")
	if err != nil {
		t.Fatal(err)
	}
	pin := h.agyProof.Load().socket
	a.Engine = false // The machine-ID probe finished before the stop.
	r.calls = nil
	if err := h.StopBox(ctx, "box_A", epoch); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || !slices.Contains(r.calls[0], pin) || !slices.Contains(r.calls[0], "ProxyCommand=false") {
		t.Fatal("stop escaped the original master")
	}
	if err := os.Remove(h.socket); err != nil {
		t.Fatal(err)
	}
	write(t, h.socket, "replacement", 0600)
	if err := h.StopBox(ctx, "box_A", epoch); !errors.Is(err, errUnproven) || len(r.calls) != 1 {
		t.Fatalf("followed a replaced master: %v", err)
	}
}

func TestIsolatedPurgeRequiresPositiveHistory(t *testing.T) {
	for _, scenario := range []string{"directory", "symlink", "file", "unshare error"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			t.Setenv("SCENARIO", scenario)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'info --format') echo "$ROOT/volumes";;
 'volume ls') if [[ $6 != label=* ]]; then echo dyna-box-box_A; fi;;
 'volume inspect') echo "local 0 $ROOT/volumes/$5/_data";;
 'unshare perl') [[ $SCENARIO != 'unshare error' ]] || exit 35; shift; exec "$@";;
 *) touch "$ROOT/touched"; exit 125;;
esac`, 0700)
			write(t, root+"/locks/box-box_A.epoch", "4\n", 0600)
			dir := root + "/volumes/dyna-box-box_A/_data/state"
			write(t, dir+"/keep", "work", 0600)
			switch scenario {
			case "directory":
				write(t, dir+"/agy/keep", "private", 0600)
			case "file":
				write(t, dir+"/agy", "file", 0600)
			case "symlink":
				if err := os.Symlink(dir, dir+"/agy"); err != nil {
					t.Fatal(err)
				}
			}
			h, err := New("user@host", t.TempDir(), "host", nativeShellRunner{}, root)
			if err != nil {
				t.Fatal(err)
			}
			write(t, h.socket, "master", 0600)
			h.restored = true
			a := box.AgyAdmission{Registration: 1, Destination: h.destination, Cutover: "active", Isolated: true}
			h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
			if err := h.ProvePlacement(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			err = h.RemoveBox(t.Context(), "box_A", 4, true, "")
			if scenario == "directory" {
				if err != box.ErrLegacyWorkspace || !h.AgyProven(a) {
					t.Fatalf("positive retention: %v", err)
				}
			} else if !errors.Is(err, errUnproven) || h.AgyProven(a) {
				t.Fatalf("unconfirmed hold: %v", err)
			}
			if _, err := os.Stat(root + "/touched"); !os.IsNotExist(err) {
				t.Fatal("ran a mutation")
			}
		})
	}
}
