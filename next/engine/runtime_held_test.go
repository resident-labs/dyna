package engine

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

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

func TestHandoffFromHeldProviderNeedsConfirmedStop(t *testing.T) {
	for _, mode := range []string{"held", "republished"} {
		t.Run(mode, func(t *testing.T) {
			r, id, _ := newAgyGateRig(t)
			s, ctx := r.actions.service, r.ctx
			sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
			for _, account := range []contract.AccountID{"a", id} {
				if _, p := r.activate(account); p != nil {
					t.Fatal(p)
				}
			}
			old := r.agyRow().Activation
			if held, err := r.st.HoldActivation(ctx, old, "unconfirmed retirement", time.Now()); err != nil || !held {
				t.Fatal(held, err)
			}
			// The session moved to PiG but still owes retirement of its agy worker.
			sqlExec(t, r.st, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES('s1','','old',?,?,?)`, old.Provider, old.Account, old.Generation)
			if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
				t.Fatal(err)
			}
			r.postForDispatch("next")
			start, err := s.engineEvent("r", contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(ctx, "s1", "new", start, false, false, "")
			if err != nil || d.Conversation.Activation.Account != "a" || d.Conversation.Harness != contract.HarnessPig {
				t.Fatal(d, err)
			}
			host := &handoffRuntime{retiringHost: retiringHost{result: errors.New("unexpected worker retirement")}}
			s.runtime.host = host
			s.runtime.handler = func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler { return nil }
			target := s.runtimeTarget(r.sessions["s1"], "", d.Conversation)
			stop := contract.AgyStopHeldRequest{Confirm: true, Account: id, Generation: old.Generation}
			r.runtimes.failStop = true
			if _, p := r.actions.AgyStopHeld(ctx, owner, stop); p == nil {
				t.Fatal("failed stop was accepted")
			}
			if err := target.serve(ctx, nil); !errors.Is(err, providerhost.ErrRetirementUnconfirmed) || host.started.Account != "" {
				t.Fatalf("unconfirmed stop released the barrier: %v %+v", err, host.started)
			}
			if rows(t, r.st, "SELECT count(*) FROM runtime_workers WHERE generation='old'") != 1 {
				t.Fatal("forgot the predecessor without a verified stop")
			}
			r.runtimes.failStop = false
			if out, p := r.actions.AgyStopHeld(ctx, owner, stop); p != nil || !out.Stopped {
				t.Fatal(out, p)
			}
			if mode == "republished" {
				if _, p := r.activate(id); p != nil || r.agyRow().Generation <= old.Generation {
					t.Fatal("same-account reactivation failed", p)
				}
			}
			before := r.agyRow()
			if err := target.serve(ctx, nil); err != nil || host.started != d.Conversation.Activation {
				t.Fatalf("PiG did not start after verified stop: %v %+v", err, host.started)
			}
			if r.agyRow() != before || rows(t, r.st, "SELECT count(*) FROM runtime_workers WHERE generation='old'") != 0 {
				t.Fatal("handoff changed the provider or kept the stopped worker's claim")
			}
		})
	}
}
