package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

func TestGovernedProfileChangeKeepsComputeAndSummarizesPrivately(t *testing.T) {
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	actions := NewAccountActions(s, nil, nil)
	if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: "p", Provider: "codex", Record: []byte("{}")}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.store.BindAccount(ctx, "a", "p", contract.ProviderOpenAI, "first"); err != nil {
		t.Fatal(err)
	}
	actions.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: []string{"m"}}}, nil
	}
	_, first, err := s.store.BeginProviderSwitch(ctx, contract.ProviderOpenAI, "a", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.PublishProviderActivation(ctx, first, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Fake agy activation only: no sign-in, host or provider access.
	_, second, err := s.store.BeginProviderSwitch(ctx, contract.ProviderAgy, "b", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.PublishProviderActivation(ctx, second, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: "workspace", Conversations: true}); p == nil {
		t.Fatal("an older agent was allowed to start a model")
	}
	hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true})
	if p != nil || !hello.ComputeOnly || hello.Harness != "" || hello.Agy != nil || len(hello.Transcripts) != 0 {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}
	runtime := make(chan contract.BoxMessageBody)
	s.runtimeFor = func(ctx context.Context, session contract.SessionID, turn contract.TurnID) (runtimeTarget, error) {
		c, err := s.store.SessionConversation(ctx, session)
		if err != nil {
			return runtimeTarget{}, err
		}
		return runtimeTarget{generation: c.Generation, serve: func(ctx context.Context, in <-chan contract.BoxMessage) error {
			for {
				select {
				case m := <-in:
					select {
					case runtime <- m.Body:
					case <-ctx.Done():
						return ctx.Err()
					}
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}}, nil
	}
	compute, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	next := func() contract.BoxMessageBody {
		t.Helper()
		select {
		case m := <-runtime:
			return m
		case m := <-compute:
			t.Fatalf("sent to compute: %T", m.Body)
		case <-time.After(3 * time.Second):
			t.Fatal("missing runtime message")
		}
		return nil
	}
	wakeSession(t, s, ctx, room, sid)
	old := next().(contract.TurnStart)
	endTurn(t, s, ctx, sid, old.Turn, testJob)
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "gem"}); p != nil {
		t.Fatal(p)
	}
	ask := next().(contract.HandoffAsk)
	if ask.Generation != old.Conversation.Generation {
		t.Fatalf("ask: %+v", ask)
	}
	if err := s.store.CheckHandoff(ctx, sid, ask.Generation, ask.Request); err != nil {
		t.Fatal(err)
	}
	wakeSession(t, s, ctx, room, sid)
	if _, p := s.HandoffResult(ctx, caller, contract.HandoffResultRequest{Generation: ask.Generation, Request: ask.Request, Summary: "progress; token=abc123abc123abc123"}); p != nil {
		t.Fatal(p)
	}
	fresh := next().(contract.TurnStart)
	if fresh.Conversation.Generation == ask.Generation || fresh.Conversation.Summary != "progress; token=[masked]" || !strings.Contains(fresh.Conversation.Recovery, "reported: 1") {
		t.Fatalf("context: %+v", fresh.Conversation)
	}
	if s.Stale(sid) {
		t.Fatal("model change restarted the box")
	}
	c, err := s.store.SessionConversation(ctx, sid)
	if err != nil || c.Activation != second || c.Workspace != "workspace" || c.Harness != contract.HarnessAgy {
		t.Fatalf("binding: %+v %v", c, err)
	}
	if harness, err := s.store.TurnHarness(ctx, sid, fresh.Turn); err != nil || harness != c.Harness {
		t.Fatalf("turn harness: %q %v", harness, err)
	}
}

func TestGovernedProfileEditsCheckTheProposedModel(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx, owner := r.actions.service, r.ctx, contract.Principal{Kind: contract.PrincipalOwner}
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	blocked := contract.Profile{Name: "opus", Model: "glm-5.3", Provider: contract.ModelProviderOpenAI, AllowedModels: []string{"glm-5.3"}, Thinking: contract.ThinkingLow}
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: blocked}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("accepted ambiguous edit: %v", p)
	}
	if _, p := s.ProfileRemove(ctx, owner, contract.ProfileRemoveRequest{Name: "opus", Replacement: "glm"}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("allowed ambiguous replacement: %v", p)
	}
	if cfg, _, err := s.profiles.Model("opus"); err != nil || cfg.ID != "claude-opus" {
		t.Fatalf("changed registry: %+v %v", cfg, err)
	}
	if session, err := s.store.Session(ctx, "s1"); err != nil || session.Profile != "opus" {
		t.Fatalf("moved session: %s %v", session.Profile, err)
	}
}

func TestSessionGatePinsReplayAndLeavesNewWorkPending(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	original := r.admit("s1")
	hello := func(workspace string) {
		t.Helper()
		if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: workspace, Conversations: true}, ""); err != nil {
			t.Fatal(err)
		}
	}
	hello("workspace")
	post := func(id contract.EventID) {
		t.Helper()
		if _, err := r.st.Post(ctx, contract.Event{ID: id, Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: time.Now(), Body: contract.PostCreated{Text: string(id)}}, []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: "s1"}, Surface: contract.SurfaceSession, Wake: true, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}}); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := func(turn contract.TurnID, replay bool) (store.SessionDispatch, error) {
		t.Helper()
		start, err := s.engineEvent("r", contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		return s.dispatchConversation(ctx, "s1", turn, start, replay, false, "")
	}
	post("initial")
	first, err := dispatch("one", false)
	if err != nil || first.Turn != "one" || first.Conversation.Activation != original.Activation || len(first.Inputs) != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	_, attempt, err := r.st.BeginProviderSwitch(ctx, contract.ProviderAnthropic, "b", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	post("later")
	replay, err := dispatch("drain", true)
	if err != nil || replay.Conversation != first.Conversation || len(replay.Inputs) != 1 || replay.Inputs[0].Seq != first.Inputs[0].Seq {
		t.Fatalf("drain: %+v %v", replay, err)
	}
	hello("replacement")
	if d, err := dispatch("replaced", true); !errors.Is(err, store.ErrWorkspaceChanged) || len(d.Inputs) > 0 || d.Turn != first.Turn {
		t.Fatalf("stale workspace: %+v %v", d, err)
	}
	hello("workspace")
	if err := r.st.HoldProviderSwitch(ctx, attempt, "unconfirmed stop", time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, err := dispatch("held", true); !errors.Is(err, store.ErrConversationHeld) || len(d.Inputs) > 0 || d.Turn != first.Turn {
		t.Fatalf("held: %+v %v", d, err)
	}
	var pending int
	if err := r.st.Read().QueryRowContext(ctx, "SELECT count(*) FROM deliveries WHERE to_id='s1' AND state='pending' AND turn IS NULL").Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending=%d %v", pending, err)
	}
}

func TestProviderAliasEditChecksSessionsOnOtherProfiles(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx, owner := r.actions.service, r.ctx, contract.Principal{Kind: contract.PrincipalOwner}
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	if got := r.admit("s3"); got.Hold != contract.ProviderHoldAmbiguous {
		t.Fatalf("expected ambiguous model: %+v", got)
	}
	// s3 runs on glm. A second profile settles the provider of that model, even
	// though no session runs on the second profile itself.
	alias := contract.Profile{Name: "route", Provider: contract.ModelProviderOpenAI, Model: "glm-5.3", AllowedModels: []string{"glm-5.3"}, Thinking: contract.ThinkingLow, AccountProvider: contract.ProviderZAI}
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Create: true, Profile: alias}); p != nil {
		t.Fatal(p)
	}
	if got := r.admit("s3"); got.Activation.Account != "z" || got.Hold != "" {
		t.Fatalf("alias did not settle provider: %+v", got)
	}
	alias.AccountProvider = contract.ProviderOpencodeGo
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: alias}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("allowed alias to cross runtime layouts: %v", p)
	}
	if _, p := s.ProfileRemove(ctx, owner, contract.ProfileRemoveRequest{Name: "route"}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("allowed alias removal to strand glm: %v", p)
	}
	if got := r.admit("s3"); got.Activation.Account != "z" || got.Hold != "" {
		t.Fatalf("denied edit changed provider: %+v", got)
	}
}
