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

func TestExecOnlyHasNoComputePath(t *testing.T) {
	for _, cutover := range []string{"", "held"} {
		t.Run("cutover="+cutover, func(t *testing.T) {
			ctx := t.Context()
			r := &runner{body: strings.Repeat("f", 32), dead: true}
			h := newTestHost(t, r)
			a := box.AgyAdmission{Registration: 5, Destination: h.destination, ExecOnly: true, Engine: true, Cutover: cutover}
			h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
			h.SetProviderProof(func(context.Context, box.AgyAdmission) (ProviderProof, func() error, error) {
				t.Fatal("requested provider authority")
				return ProviderProof{}, nil, nil
			})
			f := box.Forward{HostPath: "/data/share.sock", EnginePath: "/engine/share.sock"}
			h.forwards[f] = struct{}{}
			if _, _, err := h.ObserveExecOnly(ctx, 5, h.destination); err == nil || len(r.calls) != 0 {
				t.Fatal("observation recovered the connection")
			}
			for range 2 {
				r.dead = true
				if id, err := h.MachineID(ctx); err != nil || id != r.body {
					t.Fatal("identify", err)
				}
				if h.restored || len(h.bound) != 0 || h.agyProof.Load() != nil || h.AgyProven(a) {
					t.Fatal("identity became compute authority")
				}
			}
			pin, id, err := h.ObserveExecOnly(WithRemoteCancellation(ctx), 5, h.destination)
			if err != nil || id != r.body || !pin.Current(h) || len(pin.Retained) != 0 {
				t.Fatal("observe", err)
			}
			defer pin.Release()
			for _, args := range r.calls {
				if slices.Contains(args, "-M") || slices.Contains(args, "check") {
					continue
				}
				if !slices.Contains(args, "ProxyCommand=false") || slices.Contains(args, h.socket) || !strings.HasSuffix(args[len(args)-1], "'cat' '/etc/machine-id'") || strings.Contains(args[len(args)-1], "setsid") {
					t.Fatal("unexpected command, fallback, or replay")
				}
			}
			r.calls = nil
			for _, err := range []error{h.AddForward(ctx, f), h.RemoveForward(ctx, f), h.RemoveRoom(ctx, "/room"), h.CheckAgyAccess(ctx), h.Maintain(ctx, box.Layout{}, ""), h.RestartService(ctx, "service"), h.RequireAgyRetired(ctx, cutover)} {
				if !errors.Is(err, box.ErrExecOnly) {
					t.Fatal("compute path not denied:", err)
				}
			}
			if _, err := h.InspectAgy(ctx, h.destination, cutover); InventoryStage(err) != "exec-only-store" {
				t.Fatal("stale full inspection accepted")
			}
			if _, err := h.ListContainers(ctx); err == nil {
				t.Fatal("inventory allowed")
			}
			if _, err := h.AgyState(ctx, box.Layout{}); err == nil {
				t.Fatal("account state allowed")
			}
			if _, _, err := h.ObserveExecOnly(ctx, 6, h.destination); err == nil {
				t.Fatal("stale registration")
			}
			if _, _, err := h.ObserveExecOnly(ctx, 5, "other"); err == nil {
				t.Fatal("stale destination")
			}
			if len(r.calls) > 0 {
				t.Fatal("rejected request reached SSH")
			}
			for _, invalid := range []string{strings.Repeat("0", 32), "private identifier"} {
				r.body = invalid
				if _, id, err := h.ObserveExecOnly(ctx, 5, h.destination); err == nil || id != "" || strings.Contains(err.Error(), r.body) {
					t.Fatal("invalid identity was trusted or disclosed")
				}
				if id, err := h.MachineID(ctx); err == nil || id != "" {
					t.Fatal("identified an invalid host")
				}
			}
			r.status = 1
			if _, id, err := h.ObserveExecOnly(ctx, 5, h.destination); err == nil || id != "" || strings.Contains(err.Error(), r.body) {
				t.Fatal("failed command disclosed its output")
			}
			if err := os.Remove(h.socket); err != nil {
				t.Fatal(err)
			}
			write(t, h.socket, "replacement", 0600)
			if pin.Current(h) {
				t.Fatal("observation survived socket replacement")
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
		})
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
	if _, _, err := h.ObserveExecOnly(ctx, 1, h.destination); err == nil || len(r.calls) != 0 {
		t.Fatal("observation joined an uncertain command")
	}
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
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) {
		n++
		if n != 2 {
			return box.AgyAdmission{}, nil, errors.New("role unavailable")
		}
		return box.AgyAdmission{Registration: 1, Destination: h.destination, ExecOnly: true}, func() {}, nil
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
