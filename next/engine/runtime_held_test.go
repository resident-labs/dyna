package engine

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

type handoffRuntime struct {
	retiringHost
	started private.Activation
}

func (h *handoffRuntime) Serve(_ context.Context, a private.Activation, _ contract.SessionID, _ string, _ http.Handler) error {
	h.started = a
	return nil
}

// A session whose previous worker cannot be confirmed retired starts its next conversation at once, whether the old worker
// ran on another provider or on the same one. The provider keeps serving, and the old claim waits for the background retry.
func TestNextConversationNeverWaitsForItsPredecessor(t *testing.T) {
	for _, mode := range []string{"other provider", "same provider"} {
		t.Run(mode, func(t *testing.T) {
			r, id := newAgyGateRig(t)
			s, ctx := r.actions.service, r.ctx
			sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
			for _, account := range []contract.AccountID{"a", id} {
				if _, p := r.activate(account); p != nil {
					t.Fatal(p)
				}
			}
			old := r.agyRow().Activation
			if mode == "same provider" {
				old = r.admit("s1").Activation
			}
			sqlExec(t, r.st, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES('s1','','old',?,?,?)`, old.Provider, old.Account, old.Generation)
			if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
				t.Fatal(err)
			}
			r.postForDispatch("next")
			start, err := s.engineEvent("r", contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s1", "new", start, false, false, "")
			if err != nil || d.Conversation.Activation.Account != "a" || d.Conversation.Harness != contract.HarnessPig {
				t.Fatal(d, err)
			}
			if (d.Conversation.Activation == old) != (mode == "same provider") {
				t.Fatalf("fixture: old %+v new %+v", old, d.Conversation.Activation)
			}
			before, err := r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			host := &handoffRuntime{retiringHost: retiringHost{result: providerhost.ErrRetirementUnconfirmed}}
			s.runtime.host = host
			s.runtime.handler = func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler { return nil }
			target := s.runtimeTarget(r.sessions["s1"], "", d.Conversation)
			if err := target.serve(ctx, nil, new(runtimeAdmission)); err != nil || host.started != d.Conversation.Activation {
				t.Fatalf("the next conversation waited for its predecessor: %v %+v", err, host.started)
			}
			if err := s.retireWorkers(ctx, ""); !errors.Is(err, providerhost.ErrRetirementUnconfirmed) {
				t.Fatalf("retire: %v", err)
			}
			after, err := r.st.ProviderActivations(ctx)
			if err != nil || after.Revision != before.Revision {
				t.Fatalf("an unconfirmed retirement changed a provider: %+v %v", after, err)
			}
			if rows(t, r.st, "SELECT count(*) FROM runtime_workers WHERE generation='old'") != 1 {
				t.Fatal("forgot the predecessor without a confirmed retirement")
			}
			host.result = nil
			if err := s.retireWorkers(ctx, ""); err != nil || rows(t, r.st, "SELECT count(*) FROM runtime_workers WHERE generation='old'") != 0 {
				t.Fatalf("confirmed retirement kept the claim: %v", err)
			}
		})
	}
}
