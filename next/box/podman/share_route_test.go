package podman

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/harness/testutil"
)

// routeSSH runs the host's real shell scripts. It stands in for sshd's two reverse forwards, and for a router that stays at
// the mount's path when it ends, as after SIGKILL.
type routeSSH struct {
	localShell
	dead     bool
	launches chan routeLaunch
}

type routeLaunch struct {
	args  []string
	found os.FileInfo // what the mount's path led to, nil for nothing
	serve chan bool   // false for a host that cannot run it
	lost  chan struct{}
}

func (r *routeSSH) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "check") && r.dead {
		return nil, errors.New("master lost")
	}
	if slices.Contains(args, "-M") {
		r.dead = false
		return nil, os.WriteFile(args[slices.Index(args, "-S")+1], nil, 0600)
	}
	if slices.Contains(args, "forward") {
		path, _, _ := strings.Cut(args[slices.Index(args, "-R")+1], ":")
		return nil, routeSocket(path)
	}
	return r.localShell.Run(ctx, input, args...)
}

func routeSocket(path string) error {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	return listener.Close()
}

func (r *routeSSH) RunStream(ctx context.Context, _ io.Reader, out io.Writer, args ...string) error {
	bulk, _, _ := strings.Cut(args[slices.Index(args, "-R")+1], ":")
	if err := routeSocket(bulk); err != nil {
		return err
	}
	public := filepath.Join(filepath.Dir(filepath.Dir(bulk)), "share.sock")
	launch := routeLaunch{args: args, serve: make(chan bool), lost: make(chan struct{})}
	launch.found, _ = os.Lstat(public)
	r.launches <- launch
	select {
	case serve := <-launch.serve:
		if !serve {
			return errors.New("unknown command")
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := routeSocket(bulk + ".staged"); err != nil {
		return err
	}
	if err := os.Rename(bulk+".staged", public); err != nil {
		return err
	}
	if _, err := io.WriteString(out, "ready\n"); err != nil {
		return err
	}
	select {
	case <-launch.lost:
		return errors.New("connection lost")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func routeFixture(t *testing.T, mounted bool) (*Host, *routeSSH, box.Forward, *box.HostAdmission) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dyna-route-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	systemctl := "#!/bin/sh\nexit 3\n"
	if mounted {
		systemctl = "#!/bin/sh\nexit 0\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(systemctl), 0700); err != nil {
		t.Fatal(err)
	}
	r := &routeSSH{localShell: localShell{path: dir + ":" + os.Getenv("PATH")}, launches: make(chan routeLaunch, 4), dead: true}
	h, err := New("lab", dir, "lab", r, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Forget)
	a := &box.HostAdmission{Registration: 1, Destination: "lab"}
	h.SetHostAdmission(func(context.Context) (box.HostAdmission, error) { return *a, nil })
	f := box.Forward{HostPath: (box.Layout{HostData: dir}).HostShareSocket(), EnginePath: "/engine/share.sock"}
	return h, r, f, a
}

func (r *routeSSH) launched(t *testing.T) routeLaunch {
	t.Helper()
	select {
	case launch := <-r.launches:
		return launch
	case <-time.After(5 * time.Second):
		t.Fatal("no router started")
		return routeLaunch{}
	}
}

// settled waits until no router runs and the last one's end is dealt with.
func settled(h *Host) *shareBinding {
	s := h.share.Load()
	s.routing.Lock()
	defer s.routing.Unlock()
	return s
}

func leadsTo(t *testing.T, path, target string) bool {
	t.Helper()
	want, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Lstat(path)
	return err == nil && os.SameFile(got, want)
}

func TestTheMountWaitsForARouter(t *testing.T) {
	h, r, f, _ := routeFixture(t, true)
	h.routeLasts = 0
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	master := h.share.Load().master
	first := r.launched(t)
	if first.found != nil {
		t.Fatal("the mount could start a download on the engine's connection")
	}
	for _, option := range []string{"ControlPath=none", "ControlMaster=no", "-T", "ExitOnForwardFailure=yes", "lab"} {
		if !slices.Contains(first.args, option) {
			t.Fatalf("missing %s in %q", option, first.args)
		}
	}
	bulk, engine, _ := strings.Cut(first.args[slices.Index(first.args, "-R")+1], ":")
	if engine != f.EnginePath || first.args[len(first.args)-1] != shellCommand(filepath.Join(h.dataDir, "bin", "current", "dyna"), "share", "route", "--listen", f.HostPath, "--metadata", master, "--bulk", bulk) {
		t.Fatal(first.args)
	}
	first.serve <- true
	testutil.Eventually(t, 5*time.Second, "the router at the mount's path", func() bool {
		_, err := os.Lstat(f.HostPath)
		return err == nil
	})
	if leadsTo(t, f.HostPath, master) {
		t.Fatal("the mount reaches the engine's connection")
	}
	// The router runs for as long as the engine does, and holds up neither the host nor a second heartbeat.
	h.EnsureShareRoute()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := h.AddForward(ctx, box.Forward{HostPath: filepath.Join(h.dataDir, "other"), EnginePath: "/engine/other"}); err != nil {
		t.Fatal(err)
	}
	if len(r.launches) != 0 {
		t.Fatal("started a second router beside the first")
	}
	// The next router follows at once. Until it serves, the mount waits rather than taking its download to the master.
	close(first.lost)
	second := r.launched(t)
	if second.found != nil {
		t.Fatal("the mount could start a download on the engine's connection between two routers")
	}
	if _, err := os.Lstat(bulk); !os.IsNotExist(err) {
		t.Fatalf("a late start of the first router could still replace the second: %v", err)
	}
	if slices.Contains(second.args, bulk+":"+engine) {
		t.Fatal("reused the first router's socket")
	}
}

func TestTheMountGetsTheMasterWhenNoRouterLasts(t *testing.T) {
	for _, failure := range []string{"cannot start", "dies young"} {
		t.Run(failure, func(t *testing.T) {
			h, r, f, _ := routeFixture(t, true)
			if err := h.AddForward(t.Context(), f); err != nil {
				t.Fatal(err)
			}
			launch := r.launched(t)
			launch.serve <- failure == "dies young"
			if failure == "dies young" {
				close(launch.lost)
			}
			s := settled(h)
			if !leadsTo(t, f.HostPath, s.master) {
				t.Fatal("the mount was left without a server")
			}
			if len(r.launches) != 0 {
				t.Fatal("did not leave the next try to a heartbeat")
			}
			h.EnsureShareRoute()
			launch = r.launched(t)
			if launch.found == nil {
				t.Fatal("the mount lost its server before a router was there")
			}
			launch.serve <- true
			testutil.Eventually(t, 5*time.Second, "the router in the master's place", func() bool { return !leadsTo(t, f.HostPath, s.master) })
		})
	}
}

// A mount that starts finds its server at once, and until then nobody needs a router.
func TestAHostWithoutAMountRunsNoRouter(t *testing.T) {
	h, r, f, _ := routeFixture(t, false)
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if !leadsTo(t, f.HostPath, h.share.Load().master) || len(r.launches) != 0 {
		t.Fatal("a mount that starts now would have to wait")
	}
}

func TestANewMasterTakesTheMountOver(t *testing.T) {
	h, r, f, _ := routeFixture(t, true)
	h.routeLasts = 0
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	r.launched(t).serve <- true
	first := h.share.Load()
	testutil.Eventually(t, 5*time.Second, "the first router", func() bool {
		_, err := os.Lstat(f.HostPath)
		return err == nil
	})
	r.dead = true
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	next := r.launched(t)
	if next.found != nil {
		t.Fatal("the new master left the old router at the mount's path")
	}
	second := h.share.Load()
	if first.ctx.Err() == nil || first.master == second.master {
		t.Fatal("the old router still runs")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(second.master), "*")); len(left) != 2 {
		t.Fatalf("the new master's sockets and what else: %v", left)
	}
}

// A script or router of an earlier master can finish late. The path then belongs to the newer one.
func TestALateEndLeavesTheNewMastersPathAlone(t *testing.T) {
	h, r, f, _ := routeFixture(t, true)
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	launch := r.launched(t)
	if err := os.Remove(h.share.Load().master); err != nil {
		t.Fatal(err)
	}
	if err := routeSocket(f.HostPath); err != nil {
		t.Fatal(err)
	}
	theirs, err := os.Lstat(f.HostPath)
	if err != nil {
		t.Fatal(err)
	}
	launch.serve <- false
	settled(h)
	if now, err := os.Lstat(f.HostPath); err != nil || !os.SameFile(now, theirs) {
		t.Fatalf("took the path from the newer master: %v", err)
	}
}

// lateSSH keeps the first settle after hold is set for later, as a slow host does once the engine has stopped waiting for it.
type lateSSH struct {
	*routeSSH
	hold atomic.Bool
	late chan []string
}

func (r *lateSSH) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "check") || !strings.Contains(args[len(args)-1], "ln -T --") || !r.hold.CompareAndSwap(true, false) {
		return r.routeSSH.Run(ctx, input, args...)
	}
	r.late <- slices.Clone(args)
	return nil, context.DeadlineExceeded
}

func TestALateSettleLeavesTheNextRoutersPathAlone(t *testing.T) {
	h, r, f, _ := routeFixture(t, true)
	h.routeLasts = 0
	slow := &lateSSH{routeSSH: r, late: make(chan []string, 1)}
	h.runner = slow
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	serve := func() routeLaunch {
		launch := r.launched(t)
		launch.serve <- true
		testutil.Eventually(t, 5*time.Second, "the router serves the mount", func() bool {
			_, err := os.Lstat(f.HostPath)
			return err == nil && !leadsTo(t, f.HostPath, h.share.Load().master)
		})
		return launch
	}
	first := serve()
	slow.hold.Store(true)
	close(first.lost)
	late := <-slow.late
	settled(h)
	h.EnsureShareRoute()
	// The first router's path has to go before the second can publish its own.
	second := r.launched(t)
	if second.found != nil {
		t.Fatal("the next router started before the last one's end was settled")
	}
	second.serve <- true
	testutil.Eventually(t, 5*time.Second, "the next router serves the mount", func() bool { _, err := os.Lstat(f.HostPath); return err == nil })
	theirs, err := os.Lstat(f.HostPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), nil, late...); err != nil {
		t.Fatal(err)
	}
	if now, err := os.Lstat(f.HostPath); err != nil || !os.SameFile(now, theirs) {
		t.Fatalf("took the path from the next router: %v", err)
	}
}

func TestShareRouteFollowsRegistration(t *testing.T) {
	for _, change := range []string{"role", "destination", "registration", "forgotten"} {
		t.Run(change, func(t *testing.T) {
			h, r, f, a := routeFixture(t, true)
			if err := h.AddForward(t.Context(), f); err != nil {
				t.Fatal(err)
			}
			r.launched(t).serve <- false
			s := settled(h)
			switch change {
			case "role":
				a.ExecOnly = true
			case "registration":
				a.Registration++
			case "destination":
				a.Destination = "other"
			case "forgotten":
				h.EnsureShareRoute()
				r.launched(t)
				h.Forget()
			}
			h.EnsureShareRoute()
			s.routing.Lock()
			defer s.routing.Unlock()
			if h.share.Load() != nil || s.ctx.Err() == nil || len(r.launches) > 0 {
				t.Fatal("a router runs on a retired host")
			}
		})
	}
}
