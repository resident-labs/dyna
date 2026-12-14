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
	r.computeHello("compute")
	activation := r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "first"}, Harness: contract.HarnessPig, Activation: activation}
	start := func(id contract.TurnID) private.Conversation {
		r.now = r.now.Add(time.Second)
		r.owner("start")
		c, _ := r.dispatch(id, binding, false)
		return private.Conversation{Session: "s", Room: "r", Workspace: c.Workspace, Generation: c.Generation, Activation: c.Activation, Model: c.Model}
	}
	first := start("first")
	for _, fresh := range []bool{true, false} {
		if got, err := r.s.ClaimWorker(r.ctx, first, "first"); err != nil || got.Fresh != fresh {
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
	if _, err := r.s.ClaimWorker(r.ctx, first, "first"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed retired generation: %v", err)
	}
	if claim, err := r.s.ClaimWorker(r.ctx, second, "second"); err != nil || !claim.Fresh {
		t.Fatalf("new generation: %v %v", claim, err)
	}
	r.s.holdForTest(t, activation)
	if _, err := r.s.ClaimWorker(r.ctx, second, "second"); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("resumed with held account: %v", err)
	}
	r.end("second", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalOwner}, Body: contract.SessionCleared{Session: "s"}}); err != nil {
		t.Fatal(err)
	}
	check(second.Generation)
	check("")
}

// A parked claim isn't evidence of admission to this turn. The durable marker
// survives replay but must never be recreated after an ambiguous attempt.
func TestCapacityRetainsOnlyUnbrokenProofOfNonAdmission(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	activation := r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "model"}, Harness: contract.HarnessPig, Activation: activation}
	r.owner("start")
	first, _ := r.dispatch("first", binding, false)
	c := private.Conversation{Session: "s", Room: "r", Workspace: first.Workspace, Generation: first.Generation, Activation: activation, Model: first.Model}
	if claim, err := r.s.ClaimWorker(r.ctx, c, "first"); err != nil || !claim.Fresh || claim.Pending != "first" {
		t.Fatalf("initial: %+v %v", claim, err)
	}
	r.end("first", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.now = r.now.Add(time.Second)
	r.owner("use parked worker")
	// Dispatch observed a live generation, but its handoff timer fired
	// before bind. The new turn must still be waiting for admission.
	started := contract.Event{ID: "next", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
	if _, err := r.s.DispatchConversation(r.ctx, "s", "next", started, false, false, r.plan(binding, first.Generation)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		claim, err := r.s.ClaimWorker(r.ctx, c, "next")
		if err != nil || claim.Fresh || claim.Pending != "next" {
			t.Fatalf("parked attempt: %+v %v", claim, err)
		}
		if err := r.s.RefuseWorker(r.ctx, c, claim); err != nil {
			t.Fatal(err)
		}
	}
	r.dispatch("reconnect", binding, true)
	if claim, err := r.s.ClaimWorker(r.ctx, c, "next"); err != nil || claim.Fresh || claim.Pending != "next" {
		t.Fatalf("replay: %+v %v", claim, err)
	}
	// No release after that last claim. A later refusal cannot make it safe
	// to skip the worker, even if there are no delivery receipts.
	if _, running, err := r.s.RequestTurnStop(r.ctx, "s", r.now); err != nil || !running {
		t.Fatalf("stop: %v %v", running, err)
	}
	if claim, err := r.s.ClaimWorker(r.ctx, c, "next"); err != nil || claim.Fresh || claim.Pending != "" {
		t.Fatalf("ambiguous claim: %+v %v", claim, err)
	}
}

func TestExpiredParkPreservesStopDuringResume(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("first")
	first, _ := r.dispatch("first", b, false)
	c := private.Conversation{Session: "s", Room: "r", Generation: first.Generation, Workspace: first.Workspace, Activation: first.Activation, Model: first.Model}
	if _, err := r.s.ClaimWorker(r.ctx, c, first.Turn); err != nil {
		t.Fatal(err)
	}
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.now = r.now.Add(time.Second)
	r.owner("second")
	next, _ := r.dispatch("second", b, false)
	claim, err := r.s.ClaimWorker(r.ctx, c, next.Turn)
	if err != nil || claim.Fresh || claim.Pending != next.Turn {
		t.Fatal(claim, err)
	}
	if _, running, err := r.s.RequestTurnStop(r.ctx, "s", r.now); err != nil || !running {
		t.Fatal(running, err)
	}
	if err := r.s.ReplaceExpiredWorker(r.ctx, c, claim.Pending); err != nil {
		t.Fatal(err)
	}
	c.Generation = string(next.Turn)
	if _, err := r.s.ClaimWorker(r.ctx, c, next.Turn); !errors.Is(err, ErrAdmissionStopped) {
		t.Fatalf("replacement ignored stop: %v", err)
	}
}
