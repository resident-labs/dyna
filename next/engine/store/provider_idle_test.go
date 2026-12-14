package store

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestIdleDispatchOnlyDefersNewAffectedLegacyTurns(t *testing.T) {
	routes := LegacyRoutes{Models: map[string]bool{"target": true, "other": false}}
	for _, tc := range []struct {
		model    string
		harness  contract.Harness
		deferred bool
	}{
		{"target", contract.HarnessPig, true}, {"unknown", contract.HarnessPig, true}, {"other", contract.HarnessPig, false}, {"unknown", contract.HarnessAgy, false},
	} {
		t.Run(tc.model+string(tc.harness), func(t *testing.T) {
			r := newHandoffRig(t)
			r.owner("first")
			release := r.s.DeferLegacyDispatch(routes)
			if release == nil || r.s.DeferLegacyDispatch(routes) != nil {
				t.Fatal("expected exactly one gate")
			}
			binding := ConversationBinding{Harness: tc.harness, Model: contract.ModelChoice{ID: tc.model}}
			started := contract.Event{ID: "first", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
			dispatch := func(replay bool) SessionDispatch {
				d, err := r.s.DispatchConversation(r.ctx, "s", "one", started, replay, false, r.plan(binding, ""))
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			d := dispatch(false)
			if (d.Turn == "") != tc.deferred {
				t.Fatalf("wrong dispatch: %+v", d)
			}
			release()
			if !tc.deferred {
				return
			}
			if d = dispatch(false); d.Turn != "one" || len(d.Inputs) != 1 {
				t.Fatalf("lost first input: %+v", d)
			}
			defer r.s.DeferLegacyDispatch(routes)()
			if d = dispatch(true); d.Turn != "one" || len(d.Inputs) != 1 {
				t.Fatalf("lost replay: %+v", d)
			}
			r.owner("steer")
			if d = dispatch(false); d.Turn != "one" || len(d.Inputs) == 0 {
				t.Fatalf("lost steer: %+v", d)
			}
		})
	}
}
