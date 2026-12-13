package podman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

type runner struct {
	calls        [][]string
	dead         bool
	fail         bool
	missingFrame bool
	body         string
	status       int
}

func (r *runner) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	for i, a := range args {
		if a == "-O" && i+1 < len(args) && args[i+1] == "exit" {
			return nil, nil
		}
	}
	r.calls = append(r.calls, append([]string(nil), args...))
	for i, a := range args {
		if a == "-O" && i+1 < len(args) {
			if args[i+1] == "check" && r.dead {
				return nil, errors.New("dead")
			}
			return nil, nil
		}
		if a == "-M" {
			// Like ssh, a new master keeps an existing control socket and then serves none.
			socket := args[slices.Index(args, "-S")+1]
			if _, err := os.Lstat(socket); err == nil {
				return nil, nil
			}
			r.dead = false
			return nil, os.WriteFile(socket, nil, 0600)
		}
	}
	if r.fail {
		return nil, errors.New("lost")
	}
	if r.missingFrame {
		return []byte("partial"), nil
	}
	if strings.HasSuffix(args[len(args)-1], "'read'") {
		return []byte("0\nDYNA-END 00000000000000000002 000\n"), nil
	}
	return []byte(fmt.Sprintf("%sDYNA-END %020d %03d\n", r.body, len(r.body), r.status)), nil
}
func newTestHost(t *testing.T, r *runner) *Host {
	t.Helper()
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func TestListContainersMarksOldLayouts(t *testing.T) {
	r := &runner{body: `[{"Labels":{"dyna.box":"current","dyna.layout":"` + box.ContainerLayout + `"},"State":"running"},{"Labels":{"dyna.box":"old","dyna.shared":"2"},"State":"exited"},{"Labels":{"dyna.box":"missing"},"State":"exited"}]`}
	got, err := newTestHost(t, r).ListContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].StaleLayout || !got[1].StaleLayout || !got[2].StaleLayout {
		t.Fatalf("layout status: %+v", got)
	}
}

func TestCapacityReservesFloorWithoutCountingBoxesTwice(t *testing.T) {
	cpus, memory, disk, err := parseCapacity([]byte("8 16000 5000 90000"), 4000, 20000)
	if err != nil || cpus != 7 || memory != 12000 || disk != 90000 {
		t.Fatalf("capacity %d %d %d: %v", cpus, memory, disk, err)
	}
	if _, _, _, err := parseCapacity([]byte("8 16000 3999 90000"), 4000, 20000); err == nil {
		t.Fatal("accepted memory below floor")
	}
}

func TestCapacityCreatesHostDataBeforeDiskProbe(t *testing.T) {
	r := &runner{body: "8 16000 5000 90000"}
	h := newTestHost(t, r)
	_, _, _, err := h.capacity(context.Background(), CheckOptions{Layout: box.Layout{HostData: "/host/data"}, MemoryFloor: 4000, DiskFloor: 20000})
	if err != nil {
		t.Fatal(err)
	}
	args := r.calls[1]
	cmd := args[len(args)-1]
	if !strings.Contains(cmd, `mkdir -p -m 0700 -- "$1"; getconf`) || !strings.HasSuffix(cmd, "'probe' '/host/data'") {
		t.Fatalf("capacity command %q", cmd)
	}
}

func TestTrailerRejectsSuccessfulSSHWithoutFrame(t *testing.T) {
	for _, s := range []string{"", "ok", "xDYNA-END 00000000000000000000 000\n", "DYNA-END 00000000000000000000 999\n"} {
		if _, _, err := parseReply([]byte(s)); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	h := newTestHost(t, &runner{missingFrame: true})
	if err := h.StartContainer(context.Background(), "a"); err == nil {
		t.Fatal("accepted ssh success without a trailer")
	}
	out, status, err := parseReply([]byte("okDYNA-END 00000000000000000002 007\n"))
	if err != nil || string(out) != "ok" || status != 7 {
		t.Fatalf("reply %q %d %v", out, status, err)
	}
}
func TestContainerAndGrandchildSliceArguments(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	ctx := context.Background()
	if err := h.EnsureSlice(ctx, box.Slice{Name: "dyna-aaa-bbb-ccc.slice", CPUs: 2, MemHigh: 4, MemMax: 6, Pids: 8}); err != nil {
		t.Fatal(err)
	}
	if err := h.CreateContainer(ctx, box.ContainerSpec{Box: "a", Image: "image", Slice: "dyna-aaa-bbb-ccc.slice", Mounts: []box.Mount{{HostPath: "/host/sock/a", BoxPath: "/run/dyna/engine", ReadOnly: true}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		call   int
		suffix string
	}{
		{1, "'dyna-ensure-slice' 'dyna-aaa-bbb-ccc.slice' 'CPUQuota=200%' 'MemoryHigh=4' 'MemoryMax=6' 'TasksMax=8'"},
		{3, "'podman' '--cgroup-manager=systemd' 'create' '--name' 'a' '--userns=keep-id:uid=1000,gid=1000' '--user' '1000:1000' '--label' 'dyna.box=a' '--cgroup-parent=dyna-aaa-bbb-ccc.slice' '--cgroupns=private' '--systemd=always' '--stop-signal' 'SIGTERM' '--entrypoint' '/usr/bin/tini' '--tmpfs' '/run/dyna:mode=1777' '--env' 'HOME=/box/home' '--env' 'PI_CODING_AGENT_DIR=/box/pi' '--volume' 'dyna-box-a:/box' '--volume' '/host/sock/a:/run/dyna/engine:ro' 'image' '--' '/opt/dyna/bin/current/dyna' 'box-agent'"},
	} {
		args := r.calls[tc.call]
		if !strings.HasSuffix(args[len(args)-1], tc.suffix) {
			t.Fatalf("command %q", args[len(args)-1])
		}
	}
}
func TestNestedContainerNeeds(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	err := h.CreateContainer(context.Background(), box.ContainerSpec{Box: "a", Image: "image", Needs: []box.Need{box.NeedNestedContainers}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := r.calls[len(r.calls)-1][len(r.calls[len(r.calls)-1])-1]
	if !strings.Contains(cmd, "test -c /dev/net/tun") || !strings.Contains(cmd, "'--device' '/dev/net/tun' '--security-opt' 'unmask=/proc/sys' 'image'") || strings.Contains(cmd, "/dev/kvm") {
		t.Fatalf("command %s", cmd)
	}
}

func TestMissingDeviceIsTyped(t *testing.T) {
	r := &runner{status: 254, body: "kvm"}
	h := newTestHost(t, r)
	err := h.CreateContainer(context.Background(), box.ContainerSpec{Box: "a", Image: "image", Needs: []box.Need{box.NeedKVM}})
	var missing box.MissingDevice
	if !errors.As(err, &missing) || missing.Need != box.NeedKVM {
		t.Fatalf("error %v", err)
	}
	cmd := r.calls[len(r.calls)-1][len(r.calls[len(r.calls)-1])-1]
	if !strings.Contains(cmd, "'--device' '/dev/kvm' '--group-add' 'keep-groups' 'image'") {
		t.Fatalf("KVM command %s", cmd)
	}
}

func TestStopContainerIgnoresMissing(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	if err := h.StopContainer(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	args := r.calls[len(r.calls)-1]
	if !strings.HasSuffix(args[len(args)-1], "'podman' '--cgroup-manager=systemd' 'stop' '--ignore' 'a'") {
		t.Fatalf("command %v", args)
	}
}
func TestRemoveContainerLeavesVolumeForMove(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	if err := h.RemoveContainer(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	command := strings.ReplaceAll(r.calls[len(r.calls)-1][len(r.calls[len(r.calls)-1])-1], `'\''`, `'`)
	if len(r.calls) != 2 || !strings.Contains(command, "'podman' '--cgroup-manager=systemd' 'rm' '--ignore' '--volumes' 'a'") || strings.Contains(command, "'volume' 'rm'") || strings.Contains(command, "'volume' 'prune'") {
		t.Fatalf("commands %v", r.calls)
	}
}
func TestANewMachinesKeyStaysOutOfTheOwnersList(t *testing.T) {
	r := &runner{dead: true}
	h := newTestHost(t, r)
	h.TrustNewKey()
	if err := h.AddForward(context.Background(), box.Forward{HostPath: "/h", EnginePath: "/e"}); err != nil {
		t.Fatal(err)
	}
	masters := 0
	for _, call := range r.calls {
		if slices.Contains(call, "-M") {
			masters++
		}
		joined := strings.Join(call, " ")
		if !strings.Contains(joined, "StrictHostKeyChecking=accept-new") || !strings.Contains(joined, "UserKnownHostsFile="+h.socket+".known") {
			t.Fatalf("%v", call)
		}
		if call[len(call)-1] != "user@host" && !strings.Contains(joined, " user@host ") {
			t.Fatalf("no destination after the options: %v", call)
		}
	}
	if masters != 1 {
		t.Fatalf("%d masters: %v", masters, r.calls)
	}
	plain := newTestHost(t, &runner{})
	if slices.ContainsFunc(plain.base(), func(arg string) bool { return strings.Contains(arg, "StrictHostKeyChecking") }) {
		t.Fatal("a hand-added host keeps the owner's known_hosts")
	}
}

func TestRemoveVolumeUsesWholeNamespaceBody(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	if err := h.RemoveVolume(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	args := r.calls[len(r.calls)-1]
	command := strings.ReplaceAll(args[len(args)-1], `'\''`, `'`)
	if !strings.Contains(command, "'podman' '--cgroup-manager=systemd' 'volume' 'rm' 'dyna-box-a'") || !strings.Contains(command, "'volume' 'prune'") || !strings.Contains(command, "'pod' 'rm'") || !strings.Contains(command, "status=$?") {
		t.Fatalf("command %v", args)
	}
}

func TestForwardRestoredAfterMasterDies(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	ctx := context.Background()
	f := box.Forward{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/s"}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := h.CreateContainer(ctx, box.ContainerSpec{Box: "a", Image: "image", Slice: "dyna-a.slice", Mounts: []box.Mount{{HostPath: "/remote/sock/a", BoxPath: "/run/dyna/engine", ReadOnly: true}}}); err != nil {
		t.Fatal(err)
	}
	create := r.calls[len(r.calls)-1]
	if !strings.Contains(create[len(create)-1], "'/remote/sock/a:/run/dyna/engine:ro'") {
		t.Fatalf("socket directory mount missing: %v", create)
	}
	r.calls = nil
	r.dead = true
	if err := h.StartContainer(ctx, "box"); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	// The box mounts /remote/sock/a as a directory, so replacing engine.sock
	// during restoration does not require replacing the container mount.
	var ops []string
	for _, args := range r.calls {
		for i, a := range args {
			if a == "-O" {
				ops = append(ops, args[i+1])
			}
		}
	}
	if !reflect.DeepEqual(ops, []string{"check", "cancel", "forward", "check"}) {
		t.Fatalf("operations %v", ops)
	}
	for _, args := range r.calls {
		for i, a := range args {
			if a != "-O" || (args[i+1] != "forward" && args[i+1] != "cancel") {
				continue
			}
			want := append(h.base(), "-O", args[i+1], "-R", "/remote/sock/a/engine.sock:/local/s", "user@host")
			if !reflect.DeepEqual(args, want) {
				t.Fatalf("forward argv %v, want %v", args, want)
			}
		}
	}
}

// After an engine restart or a dead master, the old box socket is still on the host, and sshd
// refuses to forward over it. Each forward removes it first.
func TestForwardRemovesStaleHostSocketFirst(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	ctx := context.Background()
	f := box.Forward{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/s"}
	removedBeforeForward := func(stage, remove string) {
		for i, args := range r.calls {
			if len(args) > 4 && args[len(args)-4] == "forward" {
				previous := r.calls[i-1]
				if !strings.HasSuffix(previous[len(previous)-1], remove) {
					t.Fatalf("%s: the forward did not remove the old socket first", stage)
				}
				return
			}
		}
		t.Fatalf("%s: no forward in %v", stage, r.calls)
	}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	removedBeforeForward("add", `rm -f -- "$2"' 'dyna' '/remote/sock/a' '/remote/sock/a/engine.sock'`)
	r.calls = nil
	r.dead = true
	if err := h.StartContainer(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	removedBeforeForward("restore", `rm -f -- "$2"' 'dyna' '/remote/sock/a' '/remote/sock/a/engine.sock'`)
}

func forwardOps(r *runner) []string {
	var ops []string
	for _, args := range r.calls {
		if i := slices.Index(args, "-O"); i >= 0 && args[i+1] != "check" {
			ops = append(ops, args[i+1])
		}
		if strings.Contains(args[len(args)-1], "'rm' '-f'") || strings.Contains(args[len(args)-1], `rm -f -- "$2"`) {
			ops = append(ops, "rm")
		}
	}
	return ops
}

// A master answers ok to a forward it already holds. A try killed after the master took the forward, before ssh could say so,
// leaves one, and a retry that only removed the socket and asked again would have no socket and no error, for good.
func TestRetriedForwardCancelsBeforeRemovingTheSocket(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	f := box.Forward{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/s"}
	if err := h.AddForward(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	if got := forwardOps(r); !reflect.DeepEqual(got, []string{"cancel", "rm", "forward"}) {
		t.Fatalf("operations %v", got)
	}
}

// A check killed with its caller says nothing about the master. Treating it as a dead master would remove the socket of every
// box on the host, and the master, which holds those forwards, would make no new ones.
func TestCancelledCheckLeavesForwardsAlone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &cancelledCheck{}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := box.Forward{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/s"}
	if err := h.AddForward(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	r.cancel = cancel
	if err := h.StartContainer(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	r.cancel = nil
	if err := h.StartContainer(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := forwardOps(&r.runner); len(got) != 0 {
		t.Fatalf("a cancelled check touched the forwards: %v", got)
	}
}

// cancelledCheck dies with its caller while the master is checked.
type cancelledCheck struct {
	runner
	cancel context.CancelFunc
}

func (r *cancelledCheck) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	if r.cancel != nil && slices.Contains(args, "check") {
		r.cancel()
		return nil, errors.New("signal: killed")
	}
	return r.runner.Run(ctx, in, args...)
}

// failingForward refuses forwards on one path, as a heartbeat's deadline ending the restore loop partway.
type failingForward struct {
	runner
	failing string
}

func (r *failingForward) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "forward") && r.failing != "" && strings.Contains(strings.Join(args, " "), r.failing) {
		return nil, errors.New("deadline")
	}
	return r.runner.Run(ctx, in, args...)
}

// A host with many boxes on a slow link may need many tries to get its forwards back. Each try must keep what the last one
// did, and leave those boxes connected, or a short deadline never gets to the end of the list.
func TestRestoreKeepsForwardsAcrossTries(t *testing.T) {
	r := &failingForward{}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	forwards := []box.Forward{
		{Box: "a", HostPath: "/remote/sock/a/engine.sock", EnginePath: "/local/a"},
		{Box: "b", HostPath: "/remote/sock/b/engine.sock", EnginePath: "/local/b"},
	}
	for _, f := range forwards {
		if err := h.AddForward(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	generation := h.Generation()
	r.calls = nil
	r.dead = true
	r.failing = "/local/b"
	if err := h.StartContainer(ctx, "a"); err == nil {
		t.Fatal("restore passed with a forward missing")
	}
	if h.Generation() != generation {
		t.Fatal("a partial restore counted as a restore")
	}
	if got := forwardOps(&r.runner); !reflect.DeepEqual(got, []string{"cancel", "rm", "forward", "cancel", "rm"}) {
		t.Fatalf("first try %v", got)
	}
	r.calls = nil
	r.failing = ""
	if err := h.StartContainer(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := forwardOps(&r.runner); !reflect.DeepEqual(got, []string{"cancel", "rm", "forward"}) {
		t.Fatalf("second try redid a done forward: %v", got)
	}
	if h.Generation() == generation {
		t.Fatal("the finished restore was not counted")
	}
}

// A master killed with SIGKILL leaves its control socket. Each heartbeat then started one more
// master that served no socket, and every host command failed.
func TestRestartRemovesDeadMasterSocket(t *testing.T) {
	r := &runner{dead: true}
	h := newTestHost(t, r)
	if err := os.WriteFile(h.socket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.StartContainer(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if r.dead {
		t.Fatal("the new master did not serve the control socket")
	}
}

type resetRunner struct{ calls [][]string }

func (r *resetRunner) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string(nil), args...))
	for i, arg := range args {
		if arg == "-O" && args[i+1] == "exit" {
			return nil, nil
		}
		if arg == "-O" && args[i+1] == "check" {
			return nil, errors.New("no master")
		}
		if arg == "-M" {
			return nil, nil
		}
	}
	if strings.HasSuffix(args[len(args)-1], "'read'") {
		return []byte("0\nDYNA-END 00000000000000000002 000\n"), nil
	}
	return []byte("DYNA-END 00000000000000000000 000\n"), nil
}
func TestFirstUseReplacesStaleMaster(t *testing.T) {
	r := &resetRunner{}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.StartContainer(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	want := append(h.base(), "-O", "exit", "user@host")
	if !reflect.DeepEqual(r.calls[0], want) || !reflect.DeepEqual(r.calls[2], []string{"ssh", "-M", "-N", "-f", "-S", h.socket, "-o", "ControlMaster=yes", "-o", "ControlPersist=10m", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3", "-o", "StreamLocalBindUnlink=yes", "user@host"}) {
		t.Fatalf("commands %v", r.calls)
	}
}

type blockingRunner struct {
	count                    atomic.Int32
	entered, release, second chan struct{}
}

func (r *blockingRunner) Run(ctx context.Context, _ []byte, args ...string) ([]byte, error) {
	for _, a := range args {
		if a == "-O" {
			return nil, nil
		}
	}
	if r.count.Add(1) == 1 {
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		close(r.second)
	}
	return []byte("DYNA-END 00000000000000000000 000\n"), nil
}
func TestHeartbeatRunsDuringHostCommand(t *testing.T) {
	r := &blockingRunner{entered: make(chan struct{}), release: make(chan struct{}), second: make(chan struct{})}
	h, err := New("user@host", t.TempDir(), "host", r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = h.run(ctx, "long") }()
	<-r.entered
	// The first command is paused at the SSH boundary. Verify that host state
	// is available before starting a probe, and cancel to unblock a regression.
	select {
	case h.gate <- struct{}{}:
		<-h.gate
	default:
		cancel()
		<-done
		t.Fatal("heartbeat blocked by host command")
	}
	probeDone := make(chan struct{})
	go func() { defer close(probeDone); _, _ = h.run(context.Background(), "true") }()
	<-r.second
	<-probeDone
	cancel()
	<-done
}
func TestCancelledHeartbeatDoesNotWaitForHostState(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	if err := h.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h.unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.run(ctx, "true"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestHeartbeatThreeMisses(t *testing.T) {
	h := goneHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	reports := make(chan bool)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Heartbeat(ctx, ticks, box.Layout{HostData: "/data"}, func(ok bool, _ Load) { reports <- ok }, func(string, contract.PressureKind) {})
	}()
	for i := 0; i < 3; i++ {
		ticks <- time.Time{}
	}
	if <-reports {
		t.Fatal("expected unreachable")
	}
	ticks <- time.Time{}
	if <-reports {
		t.Fatal("expected another unreachable report")
	}
	cancel()
	<-done
}

func TestContainerLimitsAreSetOnTheContainerToo(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	if err := h.CreateContainer(context.Background(), box.ContainerSpec{Box: "a", Image: "image", Slice: "dyna-a.slice", CPUs: 2, MemBytes: 6}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"'--cpus=2'", "'--memory=6'"} {
		if command := r.calls[len(r.calls)-1]; !strings.Contains(command[len(command)-1], want) {
			t.Fatalf("command %q lacks %s", command[len(command)-1], want)
		}
	}
}

func TestRetainedForwardSkippedWhenTheMasterReturns(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	ctx := t.Context()
	f := box.Forward{Box: "retired", HostPath: "/remote/sock/retired/engine.sock", EnginePath: "/local/s"}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	h.SetBoxAccess(func(_ context.Context, id contract.BoxID) error {
		if id == f.Box {
			return box.ErrRetained
		}
		return nil
	})
	r.calls = nil
	if err := h.AddForward(ctx, f); !errors.Is(err, box.ErrRetained) || len(r.calls) != 0 {
		t.Fatalf("reused old forward: %v, %v", err, r.calls)
	}
	r.dead = true
	if err := h.AddForward(ctx, box.Forward{Box: "live", HostPath: "/remote/sock/live/engine.sock", EnginePath: "/local/l"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range r.calls {
		if strings.Contains(strings.Join(args, " "), "/retired/") {
			t.Fatalf("replayed old endpoint: %v", args)
		}
	}
	if _, ok := h.forwards[f]; ok {
		t.Fatal("kept retired forward")
	}
}
