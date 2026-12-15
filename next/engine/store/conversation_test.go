package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// Historical delivery fixtures care only about the selected turn and its inputs.
func (s *Store) Dispatch(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay bool) (contract.TurnID, []FeedInput, contract.ProfileName, error) {
	d, err := s.DispatchConversation(ctx, session, turn, started, replay, false, ConversationPlan{})
	return d.Turn, d.Inputs, "", err
}

func (r *handoffRig) hello(workspace string) {
	r.t.Helper()
	if err := r.s.NoteBoxHello(r.ctx, "b", contract.BoxHelloRequest{Conversations: true, Workspace: workspace}, contract.HarnessPig); err != nil {
		r.t.Fatal(err)
	}
}

// Store-internal fixtures cannot import storetest. Run an uninterrupted switch.
// holdForTest holds a's provider as a switch that stopped short leaves it, a kept as the runtime that may still run.
func (s *Store) holdForTest(t *testing.T, a private.Activation) {
	t.Helper()
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE provider_activations SET state=?,detail='held for a test' WHERE provider=? AND account=? AND generation=?", contract.ProviderHeld, a.Provider, a.Account, a.Generation); err != nil {
			return err
		}
		_, err := bumpActivation(t.Context(), tx, false)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (s *Store) activateForTurn(t *testing.T, provider contract.AccountProvider, account contract.AccountID, now time.Time) private.Activation {
	t.Helper()
	ctx := t.Context()
	before, attempt, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, provider, account, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseProviderRoute(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	if before.Live.Account != "" {
		if err := s.ProviderRuntimeStopped(ctx, before.Live, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ProviderRuntimeStarting(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishProviderActivation(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	return attempt
}

func (r *handoffRig) computeHello(workspace string) {
	r.t.Helper()
	if err := r.s.NoteBoxHello(r.ctx, "b", contract.BoxHelloRequest{ComputeOnly: true, Conversations: true, Workspace: workspace}, ""); err != nil {
		r.t.Fatal(err)
	}
}

func (r *handoffRig) plan(binding ConversationBinding, live string) ConversationPlan {
	r.t.Helper()
	snap, err := r.s.ProviderActivations(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return ConversationPlan{HandoffGeneration: live, Binding: binding, Admission: Admission{Profile: r.profile, Model: binding.Model, Activation: binding.Activation, Revision: snap.Revision}}
}

func (r *handoffRig) dispatch(turn contract.TurnID, binding ConversationBinding, replay bool) (Conversation, []FeedInput) {
	r.t.Helper()
	started := contract.Event{ID: contract.EventID("start" + string(turn)), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
	d, err := r.s.DispatchConversation(r.ctx, "s", turn, started, replay, false, r.plan(binding, ""))
	id, inputs, c := d.Turn, d.Inputs, d.Conversation
	if err != nil || id != c.Turn || c.Generation == "" {
		r.t.Fatalf("dispatch %s: id %s, conversation %+v, err %v", turn, id, c, err)
	}
	return c, inputs
}

// check asks whether the runtime conversation bound to c, on c's workspace, may act for pin.
func (r *handoffRig) check(c Conversation, pin private.Pin) error {
	r.t.Helper()
	_, _, err := r.s.CheckConversation(r.ctx, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}, pin)
	return err
}

func TestConversationReuseNeedsAnExactOwner(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, ToolPolicy: "tools", Preflight: RuntimeWaiting, Activation: private.Activation{Provider: contract.ProviderOpenAI, Account: "a", Generation: 1}}
	var previous Conversation
	for i, change := range []struct {
		name  string
		apply func()
		fresh bool
	}{
		{"first", func() {}, true},
		{"effort", func() { b.Model.Thinking = contract.ThinkingHigh }, false},
		{"compact", func() { b.CompactTokens = 42 }, false},
		{"model", func() { b.Model.ID = "n" }, true},
		{"return", func() { b.Model.ID = "m" }, true},
		{"activation", func() { b.Activation.Generation = 3 }, true},
		{"account", func() { b.Activation.Account = "b" }, true},
		{"provider", func() { b.Model.Provider = contract.ModelProviderAnthropic }, true},
		{"harness", func() { b.Harness = contract.HarnessAgy }, true},
		{"policy", func() { b.ToolPolicy = "other" }, true},
	} {
		change.apply()
		r.now = r.now.Add(time.Second)
		r.owner(change.name)
		c, _ := r.dispatch(contract.TurnID(change.name), b, false)
		if (c.Generation != previous.Generation) != change.fresh || c.ConversationBinding != b || (c.Recovery != "") != (i != 0 && change.fresh) {
			t.Fatalf("%s: previous %+v, next %+v", change.name, previous, c)
		}
		if change.fresh && c.Generation != change.name {
			t.Fatalf("%s resumed %q", change.name, c.Generation)
		}
		stored, err := r.s.SessionConversation(r.ctx, "s")
		if err != nil || stored != c {
			t.Fatalf("recorded %+v, wanted %+v: %v", stored, c, err)
		}
		r.end(c.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
		previous = c
	}
}

func TestChangingConversationQueuesWorkAndFencesOldOperations(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("first")
	a := ConversationBinding{Model: contract.ModelChoice{ID: "old"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	b := a
	b.Model.ID = "next"
	r.owner("old input")
	c, old := r.dispatch("first", a, false)
	if err := r.check(c, private.Pin{Turn: c.Turn}); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Turn: c.Turn, Delivery: old[0].Seq}); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Turn: "other", Delivery: old[0].Seq}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("wrong turn accepted receipt: %v", err)
	}
	if err := r.check(c, private.Pin{Delivery: old[0].Seq}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("receipt without its turn accepted: %v", err)
	}
	r.owner("new input")
	if got, inputs := r.dispatch("ignored", b, false); got != c || len(inputs) != 0 {
		t.Fatalf("steered during switch: %+v %+v", got, inputs)
	}
	if got, inputs := r.dispatch("replay", b, true); got != c || len(inputs) != 1 || inputs[0].Seq != old[0].Seq {
		t.Fatalf("replay changed: %+v %+v", got, inputs)
	}
	r.computeHello("replacement")
	for name, pin := range map[string]private.Pin{"conversation": {}, "turn": {Turn: c.Turn}, "output": {Output: c.Turn}} {
		if err := r.check(c, pin); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("old workspace allowed for the %s: %v", name, err)
		}
	}
	r.end(c.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.now = r.now.Add(time.Second)
	fresh, inputs := r.dispatch("second", b, false)
	if len(inputs) != 1 || inputs[0].Seq == old[0].Seq || !strings.Contains(fresh.Recovery, "restarted") || !strings.Contains(fresh.Recovery, "Last turn: first") {
		t.Fatalf("new dispatch %+v inputs %+v", fresh, inputs)
	}
	if err := r.check(fresh, private.Pin{Output: fresh.Turn}); err != nil {
		t.Fatalf("output of the active turn refused: %v", err)
	}
	for name, stale := range map[string]Conversation{"generation": c, "workspace": func() Conversation { s := fresh; s.Workspace = c.Workspace; return s }()} {
		if err := r.check(stale, private.Pin{Output: c.Turn}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("replaced %s could claim old output: %v", name, err)
		}
	}
	if err := r.check(fresh, private.Pin{Output: c.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("replacement generation could claim old output: %v", err)
	}
	if err := r.check(fresh, private.Pin{Turn: c.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old turn allowed: %v", err)
	}
	if err := r.check(c, private.Pin{Turn: fresh.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old generation allowed: %v", err)
	}
	model := fresh
	model.Model.ID = "old"
	if err := r.check(model, private.Pin{Turn: fresh.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another model allowed: %v", err)
	}
	if got, _ := r.dispatch("replay", b, true); got != fresh {
		t.Fatalf("replay lost recovery: %+v", got)
	}
	r.end(fresh.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	if err := r.check(fresh, private.Pin{Turn: fresh.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ended turn allowed: %v", err)
	}
	if err := r.check(fresh, private.Pin{Output: fresh.Turn}); err != nil {
		t.Fatalf("lost output receipt: %v", err)
	}
	if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: r.now, Body: contract.SessionCleared{Session: "s"}}); err != nil {
		t.Fatal(err)
	}
	r.owner("after clear")
	r.now = r.now.Add(time.Second)
	cleared, _ := r.dispatch("after-clear", b, false)
	if cleared.Generation == fresh.Generation || cleared.Recovery != "" {
		t.Fatalf("clear resumed or handed off old context: %+v", cleared)
	}
}

func TestClearRetiresDiscordRepliesBeforeInternalWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message contract.DiscordMessage
		waiting bool
	}{
		{"confined", contract.DiscordMessage{Confined: true}, false},
		{"legacy direct", contract.DiscordMessage{Direct: true}, false},
		{"channel", contract.DiscordMessage{}, false},
		{"waiting on job", contract.DiscordMessage{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoffRig(t)
			r.hello("workspace")
			tc.message.Channel, tc.message.Message = "100", "old"
			if err := r.s.DiscordInput(r.ctx, contract.Event{ID: "discord", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: tc.message}, "s"); err != nil {
				t.Fatal(err)
			}
			b := ConversationBinding{Harness: contract.HarnessPig}
			first, inputs := r.dispatch("first", b, false)
			if len(inputs) != 1 || inputs[0].Surface != contract.SurfaceDiscord {
				t.Fatal(inputs)
			}
			if err := r.s.DeliveryDone(r.ctx, "s", inputs[0].Seq); err != nil {
				t.Fatal(err)
			}
			if tc.waiting {
				r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, ShellJobs: 1})
				if owed, err := r.s.RepliesOwed(r.ctx, "s"); err != nil || len(owed) != 1 {
					t.Fatalf("missing waiting reply: %+v %v", owed, err)
				}
			} else {
				r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed})
			}
			if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: r.now, Body: contract.SessionCleared{Session: "s"}}); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(time.Second)
			r.owner("private task")
			fresh, work := r.dispatch("fresh", b, false)
			if len(work) != 1 || work[0].Surface == contract.SurfaceDiscord || work[0].Reply.Home.Kind == contract.ConversationDiscord {
				t.Fatalf("cross-surface input: %+v", work)
			}
			r.end(fresh.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "private answer"})
			if out, ok, err := r.s.NextDiscordReply(r.ctx); err != nil || ok {
				t.Fatalf("leaked answer: %+v %v", out, err)
			}
		})
	}
}

func TestRuntimeConversationCheckReadsOneSnapshot(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	r.now = time.Now()
	activation := r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, Activation: activation}
	r.owner("work")
	c, _ := r.dispatch("first", b, false)
	session, current, err := r.s.CheckConversation(r.ctx, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: activation, Model: b.Model}, private.Pin{Turn: c.Turn})
	if err != nil || session.ID != "s" || session.Turn != c.Turn || current != c {
		t.Fatalf("session %+v, conversation %+v: %v", session, current, err)
	}
	thinking := c
	thinking.Model.Thinking = contract.ThinkingHigh
	if err := r.check(thinking, private.Pin{Turn: c.Turn}); err != nil {
		t.Fatalf("an effort change is the same conversation: %v", err)
	}
	if _, _, err := r.s.CheckConversation(r.ctx, private.Conversation{Session: "s", Room: "other", Generation: c.Generation, Workspace: c.Workspace, Activation: activation, Model: b.Model}, private.Pin{}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another room allowed: %v", err)
	}
	if _, err := r.s.writer.Exec(`INSERT INTO session_handoffs(session,generation,request,target,expires) VALUES('s',?,'ask','{}',?)`, c.Generation, r.now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Handoff: "ask"}); err != nil {
		t.Fatalf("outstanding handoff refused: %v", err)
	}
	if _, err := r.s.writer.Exec(`UPDATE rooms SET paused_at=1 WHERE id='r'`); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Handoff: "ask"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("handoff allowed in a paused room: %v", err)
	}
	// A switch lets running work finish while it drains, and nothing once its route closes.
	_, attempt, err := r.s.BeginProviderSwitch(r.ctx, LegacyRoutes{}, activation.Provider, "next", r.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Turn: c.Turn}); err != nil {
		t.Fatalf("draining activation refused: %v", err)
	}
	if err := r.s.CloseProviderRoute(r.ctx, attempt, r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Turn: c.Turn}); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("switching activation allowed: %v", err)
	}
	if err := r.s.HoldProviderSwitch(r.ctx, attempt, "held", r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{}); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("held activation allowed: %v", err)
	}
}

func TestRuntimeConversationCheckRefusesAClosingSession(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	r.owner("work")
	c, _ := r.dispatch("first", b, false)
	if _, err := r.s.writer.Exec(`UPDATE sessions SET state='closing' WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{Output: c.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("closing session allowed: %v", err)
	}
	if _, err := r.s.writer.Exec(`UPDATE sessions SET state='closed',closed_at=1 WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	if err := r.check(c, private.Pin{}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("closed session allowed: %v", err)
	}
}

func TestAnAgentCannotUseTheParentConversation(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	r.owner("work")
	c, _ := r.dispatch("first", b, false)
	if _, _, err := r.s.CheckConversation(r.ctx, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model, Agent: "agent"}, private.Pin{Turn: c.Turn}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("agent took the session's conversation: %v", err)
	}
}

func TestLoadedSkillsFollowFreshGenerationButNotClear(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "first"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	dispatch := func(id string) private.Conversation {
		t.Helper()
		r.now = r.now.Add(time.Second)
		r.owner(id)
		turn, _ := r.dispatch(contract.TurnID(id), binding, false)
		return private.Conversation{Session: "s", Room: "r", Generation: turn.Generation, Workspace: turn.Workspace, Activation: turn.Activation, Model: turn.Model}
	}
	first := dispatch("first")
	if err := r.s.RememberSkill(r.ctx, first, "first", "paper"); err != nil {
		t.Fatal(err)
	}
	r.end("first", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	binding.Model.ID = "next"
	next := dispatch("next")
	if names, err := r.s.LoadedSkills(r.ctx, next, false); err != nil || len(names) != 1 || names[0] != "paper" {
		t.Fatalf("fresh generation: %v %v", names, err)
	}
	r.end("next", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	if err := r.s.ClearSession(r.ctx, "s", contract.Event{ID: "clear", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: r.now, Body: contract.SessionCleared{Session: "s"}}); err != nil {
		t.Fatal(err)
	}
	cleared := dispatch("after-clear")
	if names, err := r.s.LoadedSkills(r.ctx, cleared, true); err != nil || len(names) != 0 {
		t.Fatalf("after clear: %v %v", names, err)
	}
}

func TestProviderDemandCountsOpenBindings(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("workspace")
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, "custom-a", "acct", r.now)}
	r.owner("work")
	r.dispatch("first", b, false)
	if _, err := r.s.writer.Exec(`INSERT INTO agent_conversations(session,name,agent,generation,binding,workspace,provider) VALUES('s','name','agent','gen','{}','workspace','custom-b')`); err != nil {
		t.Fatal(err)
	}
	check := func(p contract.AccountProvider, want int) {
		t.Helper()
		if got, err := r.s.ProviderDemand(r.ctx, p); err != nil || got != want {
			t.Fatalf("%s demand %d want %d: %v", p, got, want, err)
		}
	}
	check("custom-a", 1)
	check("custom-b", 1)
	check(contract.ProviderOpenAI, 0)
	if _, err := r.s.writer.Exec(`UPDATE sessions SET state='closing' WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	check("custom-a", 0)
	check("custom-b", 0)
}
