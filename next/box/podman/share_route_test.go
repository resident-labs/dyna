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
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
)

// Execute the real host shell scripts. Stand in for sshd's two reverse
// forwards and leave the router's witness behind, as after SIGKILL.
type routeSSH struct {
	localShell
	dead   bool
	launch chan []string
	loss   chan struct{}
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
	command := args[len(args)-1]
	if strings.HasPrefix(command, "'/legacy'") {
		return errors.New("unknown share command")
	}
	bulk, _, _ := strings.Cut(args[slices.Index(args, "-R")+1], ":")
	if err := routeSocket(bulk); err != nil {
		return err
	}
	public := filepath.Join(filepath.Dir(filepath.Dir(bulk)), "share.sock")
	if err := routeSocket(bulk + ".route"); err != nil {
		return err
	}
	if err := os.Link(bulk+".route", bulk+".tmp"); err != nil {
		return err
	}
	if err := os.Rename(bulk+".tmp", public); err != nil {
		return err
	}
	if _, err := io.WriteString(out, "ready\n"); err != nil {
		return err
	}
	r.launch <- args
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.loss:
		return errors.New("secondary lost")
	}
}

func routeFixture(t *testing.T) (*Host, *routeSSH, box.Forward, *box.HostAdmission) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dyna-route-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &routeSSH{localShell: localShell{path: os.Getenv("PATH")}, launch: make(chan []string, 2), loss: make(chan struct{}, 1), dead: true}
	h, err := New("lab", dir, "lab", r, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Forget)
	a := &box.HostAdmission{Registration: 1, Destination: "lab"}
	h.SetHostAdmission(func(context.Context) (box.HostAdmission, error) { return *a, nil })
	f := box.Forward{HostPath: (box.Layout{HostData: dir}).HostShareSocket(), EnginePath: "/engine/share.sock"}
	if err = h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	waitPinned(t, h)
	return h, r, f, a
}

func waitPinned(t *testing.T, h *Host) *shareBinding {
	t.Helper()
	s := h.share.Load()
	if s == nil {
		t.Fatal("missing share binding")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h.share.Load() != s || s.masterID == "" {
		t.Fatal("master was not pinned")
	}
	return s
}

func (r *routeSSH) started(t *testing.T) []string {
	t.Helper()
	select {
	case args := <-r.launch:
		return args
	case <-time.After(3 * time.Second):
		t.Fatal("no share route launch")
		return nil
	}
}

func requireSocket(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected socket %s: %v", path, err)
	}
	return info
}

func TestShareRouteSecondaryFailureRecoversMaster(t *testing.T) {
	h, r, f, _ := routeFixture(t)
	ctx := t.Context()
	master := requireSocket(t, f.HostPath)
	// A legacy binary and a stray heartbeat with the wrong backend must
	// never replace the existing forward.
	h.EnsureShareRoute(ctx, f, "/legacy")
	s := waitPinned(t, h)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	h.EnsureShareRoute(cancelled, f, "/dyna")
	h.EnsureShareRoute(ctx, box.Forward{HostPath: f.HostPath, EnginePath: "/other"}, "/dyna")
	if !os.SameFile(master, requireSocket(t, f.HostPath)) {
		t.Fatal("lost original listener")
	}
	h.EnsureShareRoute(ctx, f, "/dyna")
	args := r.started(t)
	h.EnsureShareRoute(ctx, f, "/dyna")
	for _, option := range []string{"ControlPath=none", "ControlMaster=no", "-T", "ExitOnForwardFailure=yes", "lab"} {
		if !slices.Contains(args, option) {
			t.Fatalf("missing %s in %q", option, args)
		}
	}
	bulk, engine, _ := strings.Cut(args[slices.Index(args, "-R")+1], ":")
	if engine != f.EnginePath || args[len(args)-1] != shellCommand("/dyna", "share", "route", "--listen", f.HostPath, "--metadata", s.metadata, "--bulk", bulk) {
		t.Fatal(args)
	}
	if !os.SameFile(master, requireSocket(t, s.metadata)) || os.SameFile(master, requireSocket(t, f.HostPath)) {
		t.Fatal("router not fronting the original master")
	}
	// A foreground router waiting on network I/O never owns the host gate.
	other, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if err := h.AddForward(other, box.Forward{HostPath: filepath.Join(h.dataDir, "other"), EnginePath: "/engine/other"}); err != nil {
		t.Fatal(err)
	}
	r.loss <- struct{}{}
	waitPinned(t, h)
	if !os.SameFile(master, requireSocket(t, f.HostPath)) || len(r.launch) != 0 {
		t.Fatal("secondary failed to fall back to the original master")
	}
	if _, err := os.Lstat(bulk); !os.IsNotExist(err) {
		t.Fatalf("stale bulk socket: %v", err)
	}
	retry, cancel := context.WithCancel(ctx)
	h.EnsureShareRoute(retry, f, "/dyna")
	next := r.started(t)
	if slices.Contains(next, bulk+":"+engine) {
		t.Fatal("reused the previous bulk path")
	}
	cancel()
	waitPinned(t, h)
	if !os.SameFile(master, requireSocket(t, f.HostPath)) {
		t.Fatal("engine shutdown left router published")
	}
}

func TestShareRouteMasterRebindRetiresSecondary(t *testing.T) {
	h, r, f, _ := routeFixture(t)
	ctx := t.Context()
	first := h.share.Load()
	h.EnsureShareRoute(ctx, f, "/dyna")
	r.started(t)
	r.dead = true
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	second := waitPinned(t, h)
	first.mu.Lock()
	defer first.mu.Unlock()
	if first.ctx.Err() == nil || first == second || first.metadata == second.metadata {
		t.Fatal("kept previous generation")
	}
	if _, err := os.Stat(first.metadata); !os.IsNotExist(err) {
		t.Fatalf("stale metadata alias: %v", err)
	}
	master := requireSocket(t, f.HostPath)
	if !os.SameFile(master, requireSocket(t, second.metadata)) {
		t.Fatal("rebind lost the new master")
	}
	h.EnsureShareRoute(ctx, f, "/dyna")
	r.started(t)
	if err := h.RemoveForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	second.mu.Lock()
	defer second.mu.Unlock()
	if second.ctx.Err() == nil || h.share.Load() != nil {
		t.Fatal("secondary outlived removed forward")
	}
}

func TestShareRouteCrashCannotRedirectOrReplaceAnotherListener(t *testing.T) {
	for _, replace := range []string{"metadata", "public"} {
		t.Run(replace, func(t *testing.T) {
			h, r, f, _ := routeFixture(t)
			s := h.share.Load()
			h.EnsureShareRoute(t.Context(), f, "/dyna")
			r.started(t)
			path := f.HostPath
			if replace == "metadata" {
				path = s.metadata
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := routeSocket(path); err != nil {
				t.Fatal(err)
			}
			before := requireSocket(t, f.HostPath)
			r.loss <- struct{}{}
			waitPinned(t, h)
			if !os.SameFile(before, requireSocket(t, f.HostPath)) {
				t.Fatal("cleanup published an unproven listener")
			}
		})
	}
}

func TestShareRouteFollowsRegistration(t *testing.T) {
	for _, change := range []string{"role", "destination", "registration", "forgotten"} {
		t.Run(change, func(t *testing.T) {
			h, r, f, a := routeFixture(t)
			s := h.share.Load()
			switch change {
			case "role":
				a.ExecOnly = true
			case "registration":
				a.Registration++
			case "destination":
				a.Destination = "other"
			case "forgotten":
				h.EnsureShareRoute(t.Context(), f, "/dyna")
				r.started(t)
				h.Forget()
			}
			h.EnsureShareRoute(t.Context(), f, "/dyna")
			s.mu.Lock()
			defer s.mu.Unlock()
			if h.share.Load() != nil || s.ctx.Err() == nil || len(r.launch) > 0 {
				t.Fatal("launched on retired host")
			}
		})
	}
}

func TestShareRouteUnavailableKeepsLegacyForward(t *testing.T) {
	h, r, f, _ := routeFixture(t)
	// An unusable private directory on a new master must not make replay
	// depend on the optional hard link, or cause it to follow a symlink.
	dir := filepath.Dir(h.share.Load().metadata)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+".old", dir); err != nil {
		t.Fatal(err)
	}
	r.dead = true
	if err := h.AddForward(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if s := h.share.Load(); s != nil {
		select {
		case <-s.ctx.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("failed pin did not retire")
		}
	}
	h.EnsureShareRoute(t.Context(), f, "/dyna")
	requireSocket(t, f.HostPath)
	if h.share.Load() != nil || len(r.launch) > 0 {
		t.Fatal("used an untrusted private directory")
	}
}
