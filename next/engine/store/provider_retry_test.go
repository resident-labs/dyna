package store

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestProviderSwitchReleasesModelRetry(t *testing.T) {
	for _, order := range []string{"before publication", "late settlement"} {
		t.Run(order, func(t *testing.T) {
			r := newHandoffRig(t)
			r.computeHello("workspace")
			b := ConversationBinding{Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "old", r.now)}
			r.owner("work with effects")
			first, in := r.dispatch("first", b, false)
			if err := r.s.DeliveryDone(r.ctx, "s", in[0].Seq); err != nil {
				t.Fatal(err)
			}
			failure := contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 3 * 86400}
			if order == "before publication" {
				r.end(first.Turn, failure)
			}
			if _, err := r.s.writer.Exec(`UPDATE boxes SET want='stop',state='stopped' WHERE session='s'`); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(time.Second)
			b.Activation = r.s.activateForTurn(t, contract.ProviderOpenAI, "new", r.now)
			if order == "late settlement" {
				r.end(first.Turn, failure)
			}
			if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			var want string
			if err := r.s.Read().QueryRow(`SELECT want FROM boxes WHERE session='s'`).Scan(&want); err != nil || want != "run" {
				t.Fatalf("box want=%q, want run: %v", want, err)
			}
			if _, err := r.s.writer.Exec(`UPDATE boxes SET state='ready' WHERE session='s'`); err != nil {
				t.Fatal(err)
			}
			retry, work := r.dispatch("retry", b, false)
			if retry.Generation == first.Generation || retry.Activation != b.Activation || !strings.Contains(retry.Recovery, "Last turn: first.") || len(work) != 1 || work[0].Seq != in[0].Seq || !work[0].Consumed {
				t.Fatalf("expected fresh recovery without replay: %+v %+v", retry, work)
			}
			r.end(retry.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
			if err := r.s.WakeModelRetries(r.ctx, r.now.Add(4*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			var pending int
			if err := r.s.Read().QueryRow(`SELECT count(*) FROM deliveries WHERE to_id='s' AND state='pending'`).Scan(&pending); err != nil || pending != 0 {
				t.Fatalf("old timer replayed work: %d %v", pending, err)
			}
		})
	}
}

func TestProviderSwitchReleasesOnlyDisplacedRetry(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	a := ConversationBinding{Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	b := ConversationBinding{Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderAnthropic, "b", r.now)}
	if err := r.s.DiscordInput(r.ctx, contract.Event{ID: "dm", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: "500", Message: "dm", Confined: true}}, "s"); err != nil {
		t.Fatal(err)
	}
	first, dm := r.dispatch("dm-turn", a, false)
	failure := contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed}
	r.end(first.Turn, failure)
	r.now = r.now.Add(time.Minute)
	r.owner("private work")
	second, owner := r.dispatch("owner-turn", b, false)
	r.end(second.Turn, failure)
	r.now = r.now.Add(time.Minute)
	// A1 → A2 must not release A's retry or lose the link to its account.
	a.Activation = r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	var generation, deadline int64
	if err := r.s.Read().QueryRow(`SELECT activation,due FROM model_retry_inputs WHERE session='s' AND seq=?`, dm[0].Seq).Scan(&generation, &deadline); err != nil || generation != a.Activation.Generation || deadline != r.now.Add(3*time.Minute).UnixMilli() {
		t.Fatalf("retry did not follow its account: generation=%d due=%d err=%v", generation, deadline, err)
	}
	a.Activation = r.s.activateForTurn(t, contract.ProviderOpenAI, "replacement", r.now)
	if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
		t.Fatal(err)
	}
	retry, work := r.dispatch("dm-retry", a, false)
	if len(work) != 1 || work[0].Seq != dm[0].Seq || work[0].Consumed {
		t.Fatalf("want only original unacknowledged DM, got %+v", work)
	}
	r.end(retry.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	var due int64
	var wake bool
	if err := r.s.Read().QueryRow(`SELECT i.due,d.wake FROM model_retry_inputs i JOIN deliveries d ON d.to_id=i.session AND d.seq=i.seq WHERE i.seq=?`, owner[0].Seq).Scan(&due, &wake); err != nil || wake || due != r.now.Add(4*time.Minute).UnixMilli() {
		t.Fatalf("unrelated retry changed: due=%d wake=%v err=%v", due, wake, err)
	}
}

func TestProviderSwitchKeepsRetryWithoutProvenAccountChange(t *testing.T) {
	for _, scenario := range []string{"same account", "unpublished", "pre-upgrade", "no binding"} {
		t.Run(scenario, func(t *testing.T) {
			r := newHandoffRig(t)
			r.computeHello("workspace")
			b := ConversationBinding{Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "old", r.now)}
			r.owner("work")
			turn, _ := r.dispatch("first", b, false)
			if scenario == "no binding" {
				if _, err := r.s.writer.Exec(`DELETE FROM session_conversations`); err != nil {
					t.Fatal(err)
				}
			}
			r.end(turn.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
			deadline := r.now.Add(5 * time.Minute).UnixMilli()
			r.now = r.now.Add(time.Second)
			switch scenario {
			case "same account":
				r.s.activateForTurn(t, contract.ProviderOpenAI, "old", r.now)
			case "unpublished":
				_, attempt, err := r.s.BeginProviderSwitch(r.ctx, LegacyRoutes{}, contract.ProviderOpenAI, "new", r.now)
				if err != nil {
					t.Fatal(err)
				}
				if err := r.s.HoldProviderSwitch(r.ctx, attempt, "failed", r.now); err != nil {
					t.Fatal(err)
				}
			default:
				if scenario == "pre-upgrade" {
					r.s.upgradeModelRetries(t)
				}
				r.s.activateForTurn(t, contract.ProviderOpenAI, "new", r.now)
			}
			var timer, due int64
			if err := r.s.Read().QueryRow(`SELECT model_retry_at,due FROM sessions JOIN model_retry_inputs ON session=id`).Scan(&timer, &due); err != nil || timer != deadline || due != deadline {
				t.Fatalf("retry moved: timer=%d due=%d want=%d err=%v", timer, due, deadline, err)
			}
		})
	}
}

func TestRemoveLastAccountReleasesParkedRetry(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	if err := r.s.AddAgyAccount(r.ctx, "old", "old", r.now); err != nil {
		t.Fatal(err)
	}
	old := r.s.activateForTurn(t, contract.ProviderAgy, "old", r.now)
	r.owner("work")
	first, initial := r.dispatch("first", ConversationBinding{Harness: contract.HarnessAgy, Activation: old}, false)
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, OneWake: true, ModelRetryAfterSeconds: 3600})
	r.now = r.now.Add(time.Minute)
	if err := r.s.HoldLastAccount(r.ctx, old, r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.s.ProviderRuntimeStopped(r.ctx, old, r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.s.ForgetStoppedAccount(r.ctx, old, r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.s.RemoveAgyAccount(r.ctx, "old"); err != nil {
		t.Fatal(err)
	}
	fresh := r.s.activateForTurn(t, contract.ProviderAgy, "new", r.now)
	if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
		t.Fatal(err)
	}
	_, work := r.dispatch("second", ConversationBinding{Harness: contract.HarnessAgy, Activation: fresh}, false)
	if len(work) != 1 || work[0].Seq != initial[0].Seq {
		t.Fatalf("wrong work after removal: %+v", work)
	}
}
