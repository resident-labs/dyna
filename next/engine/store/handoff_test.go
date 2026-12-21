package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestPrivateHandoffDoesNotTakeWorkOrRetry(t *testing.T) {
	for _, scenario := range []string{"success", "refresh", "close", "clear", "supersede", "timeout", "disconnect", "account", "activation", "failed turn", "unavailable", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			r := newHandoffRig(t)
			r.now = time.Now()
			a := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, Activation: private.Activation{Provider: contract.ProviderOpenAI, Account: "a", Generation: 1}}
			if scenario == "legacy" {
				r.hello("workspace")
				a.Activation = private.Activation{}
			} else {
				r.computeHello("workspace")
				a.Activation = r.s.activateForTurn(t, a.Activation.Provider, a.Activation.Account, r.now)
			}
			r.owner("work")
			old, _ := r.dispatch("old", a, false)
			target := a
			target.Model.ID = "n"
			if scenario == "account" {
				target.Activation.Account = "b"
			}
			if scenario == "activation" {
				target.Activation.Generation = 3
			}
			live := old.Generation
			dispatch := func(turn contract.TurnID, replay bool) SessionDispatch {
				t.Helper()
				started := contract.Event{ID: contract.EventID("start" + string(turn)), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
				result, err := r.s.DispatchConversation(r.ctx, "s", turn, started, replay, false, r.plan(target, live))
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if d := dispatch("busy", true); d.Ask != nil || d.Turn != old.Turn || d.Conversation != old {
				t.Fatalf("changed an executing turn: %+v", d)
			}
			outcome := contract.TurnCompleted
			if scenario == "failed turn" {
				outcome = contract.TurnFailed
			}
			r.end(old.Turn, contract.TurnOutputRequest{Outcome: outcome})
			r.now = r.now.Add(time.Second)
			if scenario == "refresh" {
				target.Activation = r.s.activateForTurn(t, contract.ProviderAnthropic, "other", r.now)
				release := r.s.DeferRefreshDispatch(a.Activation)
				if d := dispatch("quiet", false); d.Ask != nil || d.Turn != "" {
					t.Fatalf("called the outgoing provider during refresh: %+v", d)
				}
				release()
			}
			first := dispatch("first", false)
			if scenario == "account" || scenario == "activation" || scenario == "failed turn" || scenario == "legacy" {
				if first.Ask != nil || !first.WaitUntil.IsZero() {
					t.Fatalf("contacted the old account: %+v", first)
				}
				r.owner("new work")
				if d := dispatch("new", false); d.Turn != "new" || d.Conversation.Recovery == "" || d.Ask != nil {
					t.Fatalf("missing recovery: %+v", d)
				}
				return
			}
			if first.Ask == nil || first.Ask.Generation != old.Generation || first.WaitUntil != r.now.Add(contract.HandoffTimeout+contract.HandoffGrace) || first.Turn != "" {
				t.Fatalf("idle ask: %+v", first)
			}
			ask := *first.Ask
			if err := r.check(old, private.Pin{Handoff: ask.Request}); err != nil {
				t.Fatal(err)
			}
			if err := r.check(old, private.Pin{Handoff: "stale"}); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("wrong request allowed: %v", err)
			}
			finish := func(summary string) {
				t.Helper()
				if err := r.s.FinishHandoff(r.ctx, "s", contract.HandoffResultRequest{Generation: ask.Generation, Request: ask.Request, Summary: summary}, r.now); err != nil {
					t.Fatal(err)
				}
			}
			r.owner("new work")
			if d := dispatch("during", false); d.Ask != nil || d.WaitUntil.IsZero() || d.Turn != "" || len(d.Inputs) != 0 {
				t.Fatalf("retried or took work: %+v", d)
			}
			switch scenario {
			case "close":
				if err := r.s.CloseSession(r.ctx, "s", contract.Event{ID: "close", Room: "r", From: contract.Principal{Kind: contract.PrincipalEngine}, Time: r.now, Body: contract.SessionClosed{Session: "s"}}); err != nil {
					t.Fatal(err)
				}
				finish("after close")
				if _, err := r.s.SessionConversation(r.ctx, "s"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("closed session still bound: %v", err)
				}
				return
			case "clear":
				if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: r.now, Body: contract.SessionCleared{Session: "s"}}); err != nil {
					t.Fatal(err)
				}
				finish("before clear")
			case "supersede":
				target = a
			case "timeout":
				r.now = first.WaitUntil
				finish("too late")
			case "disconnect":
				live = ""
			case "success", "refresh":
				finish("private progress")
				finish("duplicate")
			case "unavailable":
				finish("")
			}
			d := dispatch("new", false)
			if d.Turn != "new" || d.Ask != nil || d.Conversation.Generation == old.Generation || len(d.Inputs) != 1 || (d.Conversation.Recovery == "") != (scenario == "clear") {
				t.Fatalf("destination: %+v", d)
			}
			if err := r.check(old, private.Pin{Handoff: ask.Request}); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("stale summary call authorized: %v", err)
			}
			finish("late")
			want := ""
			if scenario == "success" || scenario == "refresh" {
				want = "private progress"
			}
			if d.Conversation.Summary != want {
				t.Fatalf("summary=%q want %q", d.Conversation.Summary, want)
			}
			if again := dispatch("replay", true); again.Conversation != d.Conversation {
				t.Fatalf("replayed different context: %+v", again)
			}
			r.end(d.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
			if c, err := r.s.SessionConversation(r.ctx, "s"); err != nil || c.Recovery != "" || c.Summary != "" {
				t.Fatalf("retained accepted handoff: %+v, %v", c, err)
			}
		})
	}
}
