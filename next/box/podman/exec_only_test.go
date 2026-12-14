package podman

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestExecOnlyHasNoComputePath(t *testing.T) {
	ctx := t.Context()
	r := &runner{body: strings.Repeat("f", 32), dead: true}
	h := newTestHost(t, r)
	a := box.HostAdmission{Registration: 5, Destination: h.destination, ExecOnly: true}
	h.SetHostAdmission(func(context.Context) (box.HostAdmission, error) { return a, nil })
	f := box.Forward{HostPath: "/data/share.sock", EnginePath: "/engine/share.sock"}
	h.forwards[f] = struct{}{}
	for range 2 {
		r.dead = true
		if id, err := h.MachineID(ctx); err != nil || id != r.body {
			t.Fatal("identify", err)
		}
		if h.restored || len(h.bound) != 0 {
			t.Fatal("identity became compute authority")
		}
	}
	for _, args := range r.calls {
		if slices.Contains(args, "-M") || slices.Contains(args, "check") {
			continue
		}
		if !slices.Contains(args, "ProxyCommand=false") || slices.Contains(args, h.socket) || !strings.HasSuffix(args[len(args)-1], "'cat' '/etc/machine-id'") || strings.Contains(args[len(args)-1], "setsid") {
			t.Fatal("unexpected command, fallback, or replay")
		}
	}
	r.calls = nil
	for _, err := range []error{h.AddForward(ctx, f), h.RemoveForward(ctx, f), h.RemoveRoom(ctx, "/room"), h.Maintain(ctx, box.Layout{}, ""), h.RestartService(ctx, "service")} {
		if !errors.Is(err, box.ErrExecOnly) {
			t.Fatal("compute path not denied:", err)
		}
	}
	if _, err := h.ListContainers(ctx); err == nil {
		t.Fatal("inventory allowed")
	}
	if len(r.calls) > 0 {
		t.Fatal("rejected request reached SSH")
	}
	for _, invalid := range []string{strings.Repeat("0", 32), "private identifier"} {
		r.body = invalid
		if id, err := h.MachineID(ctx); err == nil || id != "" {
			t.Fatal("identified an invalid host")
		}
	}
	r.calls = nil
	a.ExecOnly = false
	if _, err := h.MachineID(ctx); err == nil || len(r.calls) != 0 {
		t.Fatal("same ID changed role")
	}
	a.Registration++
	if _, err := h.MachineID(ctx); err == nil || len(r.calls) != 0 {
		t.Fatal("followed a same-name re-add")
	}
}

func TestExecOnlyUncertaintyAndHostScope(t *testing.T) {
	ctx := t.Context()
	r := &runner{body: strings.Repeat("a", 32)}
	h := newTestHost(t, r)
	bindExecOnly(t, h)
	if _, err := h.MachineID(ctx); err != nil {
		t.Fatal(err)
	}
	h.pendingCancels["pending"] = struct{}{}
	r.calls = nil
	if _, _, _, err := h.RunHostexec(ctx, contract.HostexecRunArgs{Argv: []string{"true"}}, "op"); err != nil {
		t.Fatal(err)
	}
	if err := h.StopHostexec(ctx, "scope"); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 2 || len(h.pendingCancels) != 1 {
		t.Fatal("host exec joined a managed command")
	}
	for _, args := range r.calls {
		if !slices.Contains(args, "ControlPath=none") {
			t.Fatal("host exec used managed master")
		}
	}
}

func TestHeartbeatNeverDefaultsToComputeOnRoleFailure(t *testing.T) {
	r := &runner{}
	h := newTestHost(t, r)
	write(t, h.socket, "fixture", 0600)
	n := 0
	h.SetHostAdmission(func(context.Context) (box.HostAdmission, error) {
		n++
		if n != 2 {
			return box.HostAdmission{}, errors.New("role unavailable")
		}
		return box.HostAdmission{Registration: 1, Destination: h.destination, ExecOnly: true}, nil
	})
	heartbeatReports(t, h, 5)
	scripts := 0
	for _, args := range r.calls {
		if slices.Contains(args, "check") {
			continue
		}
		scripts++
		if !strings.Contains(args[len(args)-1], "dyna-cpus") || !slices.Contains(args, "ProxyCommand=false") {
			t.Fatal("role failure dispatched full probe")
		}
	}
	if scripts != 1 {
		t.Fatalf("dispatched %d scripts on one valid role observation", scripts)
	}
}
