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
	r.hello("compute")
	r.owner("work")
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "model"}, Harness: contract.HarnessPig, Activation: r.activate(contract.ProviderOpenAI, "a")}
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
	r.hello("replacement")
	if err := ack(next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old workspace still accepted: %v", err)
	}
}
