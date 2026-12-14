package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestRuntimeReceiptCannotConsumeAReassignedInput(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	r.owner("work")
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "model"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	first, inputs := r.dispatch("first", binding, false)
	seq := inputs[0].Seq
	ack := func(c Conversation) error {
		return r.s.RuntimeDeliveryDone(r.ctx, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}, c.Turn, seq)
	}
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed})
	r.now = r.now.Add(time.Second)
	r.owner("continue")
	next, _ := r.dispatch("next", binding, false)
	if next.Generation != first.Generation {
		t.Fatal("test requires a retry on the same generation")
	}
	if err := ack(first); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old turn acknowledged the retry: %v", err)
	}
	for range 2 {
		if err := ack(next); err != nil {
			t.Fatal(err)
		}
	}
	r.computeHello("replacement")
	if err := ack(next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old workspace still accepted: %v", err)
	}
}

func TestWorkerLossDoesNotRepeatAnUnacknowledgedWrite(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("write one")
	old, initial := r.dispatch("first", b, false)
	worker := private.Conversation{Session: "s", Room: "r", Generation: old.Generation, Workspace: old.Workspace, Activation: old.Activation, Model: old.Model}
	if _, err := r.s.ClaimWorker(r.ctx, worker, old.Turn); err != nil {
		t.Fatal(err)
	}
	r.owner("write two")
	_, steer := r.dispatch("again", b, false)
	if len(steer) != 1 || steer[0].Queue == nil {
		t.Fatalf("missing steer: %+v", steer)
	}
	out := contract.TurnOutputRequest{Turn: old.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseInterrupted}
	event := contract.Event{ID: "lost", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Body: contract.TurnEnded{Session: "s", Turn: out.Turn, Outcome: out.Outcome, Cause: out.Cause}}
	if err := r.s.EndLostConversation(r.ctx, "s", out, event); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Second)
	r.owner("check progress")
	next, inputs := r.dispatch("next", b, false)
	if next.Generation == old.Generation || next.Recovery == "" || len(inputs) != 3 || inputs[0].Seq != initial[0].Seq || inputs[1].Seq != steer[0].Seq || inputs[2].Consumed {
		t.Fatalf("recovery: %+v %+v", next, inputs)
	}
	for _, input := range inputs[:2] {
		if !input.Consumed || !input.Uncertain {
			t.Fatalf("ambiguous command would execute again: %+v", input)
		}
	}
}
