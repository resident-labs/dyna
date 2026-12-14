package runtime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/store"
)

// Run the framed host commands, including the retaining stop, against the
// restart fixture. Stand in for ssh -R with real Unix listeners and proxies.
type standingSSH struct {
	sshForwards
	failBind bool
}

func (r *standingSSH) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "-R") {
		if r.failBind && slices.Contains(args, "forward") {
			return nil, errors.New("forward refused")
		}
		return r.sshForwards.Run(ctx, input, args...)
	}
	return (&nativePinnedRunner{}).Run(ctx, input, args...)
}

func TestStandingBoxForward(t *testing.T) {
	f := newRestartFixture(t)
	b := f.runtime
	ctx := t.Context()
	r := &standingSSH{}
	t.Cleanup(func() {
		for path := range r.listeners {
			r.close(path)
		}
	})
	b.Sockets = api.NewSockets(api.New(socketOnlyService{}, nil), b.Runtime, 0, nil)
	t.Cleanup(func() { _ = b.Sockets.Close() })
	h, err := podman.New("user@host", t.TempDir(), "old", r, f.root)
	if err != nil {
		t.Fatal(err)
	}
	b.hosts["old"] = h
	a := store.RetainedAllocation{Host: "old", SSH: "user@host", Registration: 1}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) {
		return box.AgyAdmission{Registration: a.Registration, Destination: a.SSH}, func() {}, nil
	})
	if err := b.Sockets.AddSessionBox("b", "s", "r", true); err != nil {
		t.Fatal(err)
	}
	if err := h.AddForward(ctx, b.forward("b")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		old := b.forward("b")
		finish, ok := b.FenceBox("b")
		if !ok {
			t.Fatal("could not fence box")
		}
		current, err := b.RearmStandingBox(ctx, a, "b", "s", "r")
		if err != nil || !current() {
			t.Fatalf("rebind: %v", err)
		}
		finish(false)
		if len(r.listeners) != 1 || b.forward("b").EnginePath == old.EnginePath {
			t.Fatalf("forward leak or reused endpoint: %v", r.listeners)
		}
		if _, err := os.Lstat(old.EnginePath); !os.IsNotExist(err) {
			t.Fatalf("old engine endpoint survived: %v", err)
		}
		if err := h.AddForward(ctx, old); err == nil {
			t.Fatal("a stale restore replaced the new forward")
		}
		transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", old.HostPath)
		}}
		client := http.Client{Timeout: 5 * time.Second, Transport: transport}
		res, err := client.Get("http://box/")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("unreachable after a cycle: %d", res.StatusCode)
		}
	}
	for _, dir := range []string{f.workspace, f.stack} {
		assertRestartFile(t, dir, "old-work", true)
	}
	r.failBind = true
	finish, ok := b.FenceBox("b")
	if !ok {
		t.Fatal("could not fence box")
	}
	defer finish(false)
	if _, err := b.RearmStandingBox(ctx, a, "b", "s", "r"); err == nil || len(r.listeners) != 0 {
		t.Fatalf("failed bind accepted or left a forward: %v %v", err, r.listeners)
	}
}
