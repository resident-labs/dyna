package engine

import (
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestLostRuntimeRestartCompletesSameAccountReplacement(t *testing.T) {
	for _, at := range []string{"before stop a", "after stop a", "stop recorded", "before start a", "after start a"} {
		t.Run(at, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			if _, p := r.activate("a"); p != nil {
				t.Fatal(p)
			}
			old := r.admit("s1").Activation
			if pending, err := r.st.RecoverProviderSwitches(r.ctx, time.Now()); err != nil || len(pending) != 0 {
				t.Fatal("restart disturbed active runtime", pending, err)
			}
			r.heldThroughout(old)
			if at == "stop recorded" {
				if _, _, err := r.st.BeginLostRuntimeSwitch(r.ctx, old, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := r.actions.stopLive(r.ctx, old, r.runtimes.Stop); err != nil {
					t.Fatal(err)
				}
			} else {
				r.runtimes.crashAt = at
				done := make(chan struct{})
				go func() { defer close(done); r.actions.recoverLostRuntime(r.ctx, old) }()
				<-done
				if !r.runtimes.crashed {
					t.Fatalf("did not interrupt at %s", at)
				}
				r.runtimes.crashAt = ""
			}
			pending, err := r.st.RecoverProviderSwitches(r.ctx, time.Now())
			if err != nil || !slices.Equal(pending, []private.Activation{old}) {
				t.Fatal(pending, err)
			}
			snapshot, err := r.st.ProviderActivations(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			stopped := snapshot.Providers[old.Provider]
			if !stopped.Recovering() {
				t.Fatal(stopped)
			}
			r.runtimes.calls = nil
			f := &refreshRuntimes{fakeRuntimes: r.runtimes}
			r.actions.SetProviderRuntimes(f, contract.HarnessPig)
			r.actions.service.SetRuntime(r.ctx, r.ctx, &lostLinkHost{}, nil)
			for _, lost := range pending {
				r.actions.RecoverLostRuntime(lost)
			}
			r.actions.healWG.Wait()
			snapshot, err = r.st.ProviderActivations(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			fresh := snapshot.Providers[old.Provider]
			if !fresh.Serving() || fresh.Generation <= stopped.Attempt.Generation || fresh.Account != old.Account || f.names[old.Provider] != fresh.Activation {
				t.Fatalf("after restart: %+v", fresh)
			}
			want := []string{"stop a", "start a"}
			if at == "stop recorded" {
				want = want[1:]
			}
			if !slices.Equal(f.calls, want) || (len(f.published) == 1) != (stopped.Live == old) {
				t.Fatalf("stop and restart: %v published=%v", f.calls, f.published)
			}
		})
	}
}

func TestLostRuntimeRestartPreservesPublishedReceiptRequirement(t *testing.T) {
	r, f, req := refreshRig(t)
	old := f.names[contract.ProviderAnthropic]
	f.crashAt = "before stop a"
	done := make(chan struct{})
	go func() { defer close(done); r.actions.AccountsRefresh(r.ctx, owner, req) }()
	<-done
	if !f.crashed {
		t.Fatal("did not interrupt idle refresh")
	}
	f.crashAt = ""
	f.calls = nil
	f.missingReceipt = true
	pending, err := r.st.RecoverProviderSwitches(r.ctx, time.Now())
	if err != nil || !slices.Equal(pending, []private.Activation{old}) {
		t.Fatal(pending, err)
	}
	if r.actions.recoverLostRuntime(r.ctx, old) || len(f.calls) != 0 {
		t.Fatalf("removed a published runtime without a receipt: %v", f.calls)
	}
	// Each stop, including the one interrupted before removal, must require
	// proof of the same original source. The held retry is the third call.
	f.missingReceipt = false
	if _, problem := r.activate(old.Account); problem != nil || !slices.Equal(f.calls, []string{"stop a", "start a"}) || !slices.Equal(f.published, []private.Activation{old, old, old}) {
		t.Fatal(problem, f.calls, f.published)
	}
}

func TestRestartRevokesOnlyNonServingExits(t *testing.T) {
	for _, state := range []string{"draining", "switching", "held", "recovering"} {
		t.Run(state, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			old := storetest.Activate(t, r.st, contract.ProviderVibe, "old")
			storetest.Activate(t, r.st, contract.ProviderAgy, "still-serving")
			var want []private.Activation
			switch state {
			case "held":
				storetest.Hold(t, r.st, old)
			case "recovering":
				if _, _, err := r.st.BeginLostRuntimeSwitch(r.ctx, old, time.Now()); err != nil {
					t.Fatal(err)
				}
				want = []private.Activation{old}
			default:
				_, attempt, err := r.st.BeginProviderSwitch(r.ctx, store.LegacyRoutes{}, old.Provider, "next", time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if state == "switching" {
					if err := r.st.CloseProviderRoute(r.ctx, attempt, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
			}
			pending, err := r.actions.RecoverProviderSwitches(r.ctx)
			if err != nil || !slices.Equal(pending, want) || !slices.Equal(r.runtimes.revoked, []private.Activation{old}) {
				t.Fatalf("pending=%v revoked=%v error=%v", pending, r.runtimes.revoked, err)
			}
		})
	}
}
