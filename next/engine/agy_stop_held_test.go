package engine

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func heldAgyRig(t *testing.T) (*gateRig, contract.AgyStopHeldRequest) {
	t.Helper()
	r, id, _ := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if _, problem := r.activate(id); problem != nil {
		t.Fatal(problem)
	}
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	storetest.Hold(t, r.st, r.agyRow().Activation)
	if err := r.st.ResetEngineHosts(r.ctx); err != nil {
		t.Fatal(err)
	}
	// The restarted engine offers only PiG activation. No credentials, token,
	// verification service or compute identity are available to help recovery.
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig)
	r.actions.SetAgyVerifier(nil)
	r.actions.credentials = nil
	if err := os.Remove(r.actions.service.layout.HostAgyToken(string(id))); err != nil {
		t.Fatal(err)
	}
	r.runtimes.calls = nil
	return r, contract.AgyStopHeldRequest{Confirm: true, Account: id, Generation: r.runtimes.names[contract.ProviderAgy].Generation}
}

func (r *gateRig) agyRow() store.ProviderActivation {
	r.t.Helper()
	snap, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return snap.Providers[contract.ProviderAgy]
}

func TestAgyStopHeldWithoutActivation(t *testing.T) {
	r, req := heldAgyRig(t)
	before := r.agyRow()
	preview := contract.AgyStopHeldRequest{}
	want := contract.AgyStopHeldResponse{Account: req.Account, Generation: req.Generation}
	if out, p := r.actions.AgyStopHeld(r.ctx, owner, preview); p != nil || out != want || r.agyRow() != before || len(r.runtimes.calls) != 0 || len(r.runtimes.revoked) != 0 {
		t.Fatal(out, p, r.runtimes.calls)
	}
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.runtimes.probe = func(string) { cancel() } // owner disconnects during stop
	want.Stopped = true
	if out, p := r.actions.AgyStopHeld(ctx, owner, req); p != nil || out != want {
		t.Fatal(out, p)
	}
	if !slices.Equal(r.runtimes.calls, []string{"stop " + string(req.Account)}) || !slices.Equal(r.runtimes.revoked, []private.Activation{before.Live}) {
		t.Fatal(r.runtimes.calls, r.runtimes.revoked)
	}
	before.Live = private.Activation{}
	if got := r.agyRow(); got != before || got.State != contract.ProviderHeld {
		t.Fatalf("changed more than Live: %+v", got)
	}
	if out, p := r.actions.AgyStopHeld(r.ctx, owner, preview); p != nil || out != (contract.AgyStopHeldResponse{}) {
		t.Fatal(out, p)
	}
	if _, p := r.actions.AgyStopHeld(r.ctx, owner, req); p == nil || len(r.runtimes.calls) != 1 {
		t.Fatal("repeated stale stop", p)
	}
}

func TestAgyStopHeldRefusals(t *testing.T) {
	r, req := heldAgyRig(t)
	refuse := func(c contract.Principal, q contract.AgyStopHeldRequest) {
		t.Helper()
		before := r.agyRow()
		if got, p := r.actions.AgyStopHeld(r.ctx, c, q); p == nil || got.Stopped || before != r.agyRow() || len(r.runtimes.revoked) != 0 || len(r.runtimes.calls) != 0 {
			t.Fatalf("unsafe stop: %+v, %v, %v", q, p, r.runtimes.calls)
		}
	}
	refuse(contract.Principal{Kind: contract.PrincipalSession, Session: "s4"}, req)
	for _, q := range []contract.AgyStopHeldRequest{{Confirm: true}, {Confirm: true, Generation: req.Generation}, {Confirm: true, Account: req.Account}, {Account: req.Account, Generation: req.Generation}, {Confirm: true, Account: "other", Generation: req.Generation}, {Confirm: true, Account: req.Account, Generation: req.Generation + 1}} {
		refuse(owner, q)
	}
	r.actions.switchMu.Lock()
	refuse(owner, req)
	r.actions.switchMu.Unlock()
	release, ok := r.actions.service.AgyExclusive()
	if !ok {
		t.Fatal("unexpected lock")
	}
	refuse(owner, req)
	release()
	r.actions.SetProviderRuntimes(nil)
	refuse(owner, req)
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig)
	for _, state := range []contract.ProviderSwitchState{contract.ProviderActive, contract.ProviderDraining, contract.ProviderSwitching} {
		sqlExec(t, r.st, "UPDATE provider_activations SET state=?", state)
		refuse(owner, req)
	}
	sqlExec(t, r.st, "UPDATE provider_activations SET state=?,account='',generation=0,target=live_account,attempt=live_generation", contract.ProviderHeld)
	refuse(owner, req) // interrupted launch, not the published generation
	sqlExec(t, r.st, "UPDATE provider_activations SET account=live_account,generation=live_generation,target='',attempt=0")
	sqlExec(t, r.st, "UPDATE agy_cutover SET state='held'")
	refuse(owner, req)
	sqlExec(t, r.st, "DELETE FROM agy_cutover")
	refuse(owner, req)
}

func TestAgyStopHeldFailureKeepsRecord(t *testing.T) {
	r, req := heldAgyRig(t)
	before := r.agyRow()
	r.runtimes.failStop = true
	if got, p := r.actions.AgyStopHeld(r.ctx, owner, req); p == nil || got.Stopped || before != r.agyRow() {
		t.Fatal(got, p)
	}
	r.runtimes.failStop = false
	r.runtimes.probe = func(string) {
		sqlExec(t, r.st, "UPDATE provider_activations SET live_generation=live_generation+1,generation=generation+1")
	}
	before.Live.Generation++
	before.Generation++
	if got, p := r.actions.AgyStopHeld(r.ctx, owner, req); p == nil || got.Stopped || before != r.agyRow() {
		t.Fatal("cleared a successor", got, p)
	}
	if _, p := r.actions.AgyStopHeld(r.ctx, owner, req); p == nil || len(r.runtimes.calls) != 2 {
		t.Fatal("stale confirmation reached stop", p)
	}
}
