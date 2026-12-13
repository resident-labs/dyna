package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestWorkerClaimOutlivesClearAndReplacement(t *testing.T) {
	r := newHandoffRig(t)
	r.hello("compute")
	_, activation, err := r.s.BeginProviderSwitch(r.ctx, contract.ProviderOpenAI, "a", r.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.PublishProviderActivation(r.ctx, activation, r.now); err != nil {
		t.Fatal(err)
	}
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "first"}, Harness: contract.HarnessPig, Activation: activation}
	start := func(id contract.TurnID) private.Conversation {
		r.now = r.now.Add(time.Second)
		r.owner("start")
		c, _ := r.dispatch(id, binding, false)
		return private.Conversation{Session: "s", Room: "r", Workspace: c.Workspace, Generation: c.Generation, Activation: c.Activation, Model: c.Model}
	}
	first := start("first")
	for _, fresh := range []bool{true, false} {
		if got, err := r.s.ClaimWorker(r.ctx, first); err != nil || got != fresh {
			t.Fatalf("fresh=%v want %v: %v", got, fresh, err)
		}
	}
	check := func(want string) {
		t.Helper()
		workers, err := r.s.RetiringWorkers(r.ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && len(workers) == 0 {
			return
		}
		if len(workers) != 1 || workers[0].Generation != want || workers[0].Activation != binding.Activation {
			t.Fatalf("wanted to retire %q, got %+v", want, workers)
		}
		if err := r.s.ForgetWorker(r.ctx, workers[0]); err != nil {
			t.Fatal(err)
		}
	}
	check("")
	r.end("first", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	binding.Model.ID = "second"
	second := start("second")
	check(first.Generation)
	if _, err := r.s.ClaimWorker(r.ctx, first); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed retired generation: %v", err)
	}
	if fresh, err := r.s.ClaimWorker(r.ctx, second); err != nil || !fresh {
		t.Fatalf("new generation: %v %v", fresh, err)
	}
	if ok, err := r.s.HoldActivation(r.ctx, activation, "test", r.now); err != nil || !ok {
		t.Fatalf("hold: %v %v", ok, err)
	}
	if _, err := r.s.ClaimWorker(r.ctx, second); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("resumed with held account: %v", err)
	}
	r.end("second", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalOwner}, Body: contract.SessionCleared{Session: "s"}}); err != nil {
		t.Fatal(err)
	}
	check(second.Generation)
	check("")
}
