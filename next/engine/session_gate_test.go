package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestSessionGateKeepsLocalConversationUntilActivation(t *testing.T) {
	s, room, _, _ := agySetup(t)
	sid := startOn(t, s, room, "legacy", "other", "host")
	readySession(t, s, sid)
	ctx := t.Context()
	hello, problem := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{Workspace: "new-binary", Conversations: true, ComputeOnly: true})
	if problem != nil || hello.ComputeOnly || hello.Harness != contract.HarnessPig {
		t.Fatalf("legacy hello: %+v %v", hello, problem)
	}
	var split bool
	if err := s.store.Read().QueryRowContext(ctx, "SELECT conversations FROM box_workspaces WHERE box=? AND generation='new-binary'", hello.Box).Scan(&split); err != nil || split {
		t.Fatalf("legacy workspace marked split: %v %v", split, err)
	}
}

func activateTestModel(t *testing.T, s *Service, models ...string) private.Activation {
	t.Helper()
	if len(models) == 0 {
		models = []string{"m"}
	}
	ctx := t.Context()
	actions := s.providerGate
	if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: "p", Provider: "codex", Record: []byte("{}")}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.store.BindAccount(ctx, "a", "p", contract.ProviderOpenAI, "first"); err != nil {
		t.Fatal(err)
	}
	actions.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: models}}, nil
	}
	return storetest.Activate(t, s.store, contract.ProviderOpenAI, "a")
}

func TestGovernedProfileChangeKeepsComputeAndSummarizesPrivately(t *testing.T) {
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	first := activateTestModel(t, s)
	// Fake agy activation only: no sign-in, host or provider access.
	if err := s.store.AddAgyAccount(ctx, "b", "fixture", time.Now()); err != nil {
		t.Fatal(err)
	}
	second := storetest.Activate(t, s.store, contract.ProviderAgy, "b")
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: "workspace", Conversations: true}); p == nil {
		t.Fatal("an older agent was allowed to start a model")
	}
	hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true})
	if p != nil || !hello.ComputeOnly || hello.Harness != "" || hello.Agy != nil || len(hello.Transcripts) != 0 {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}
	dispatch := func(turn contract.TurnID, live string) store.SessionDispatch {
		t.Helper()
		start, err := s.engineEvent(room, contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		start.Time = start.Time.Add(time.Second)
		d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, turn, start, false, false, live)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	wakeSession(t, s, ctx, room, sid)
	old := dispatch("old", "")
	if old.Turn != "old" || old.Conversation.Activation != first {
		t.Fatalf("old: %+v", old)
	}
	endTurn(t, s, ctx, sid, old.Turn, testJob)
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "gem"}); p != nil {
		t.Fatal(p)
	}
	ask := dispatch("summary", old.Conversation.Generation).Ask
	if ask == nil || ask.Generation != old.Conversation.Generation {
		t.Fatalf("ask: %+v", ask)
	}
	outgoing := private.Conversation{Session: sid, Room: room, Generation: old.Conversation.Generation, Workspace: old.Conversation.Workspace, Activation: first, Model: old.Conversation.Model}
	if _, _, err := s.store.CheckConversation(ctx, outgoing, private.Pin{Handoff: ask.Request}); err != nil {
		t.Fatal(err)
	}
	wakeSession(t, s, ctx, room, sid)
	if _, p := s.HandoffResult(ctx, caller, contract.HandoffResultRequest{Generation: ask.Generation, Request: ask.Request, Summary: "progress; token=abc123abc123abc123"}); p != nil {
		t.Fatal(p)
	}
	fresh := dispatch("new", old.Conversation.Generation)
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
	// A provider setup refusal never reached the incoming harness. Only a
	// fresh wake should try again, with the same handoff and original input.
	if _, problem := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: fresh.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseSetupFailed, Error: "test setup refused"}); problem != nil {
		t.Fatal(problem)
	}
	if idle := dispatch("idle", ""); idle.Turn != "" || idle.Ask != nil {
		t.Fatalf("retried refused setup: %+v", idle)
	}
	wakeSession(t, s, ctx, room, sid)
	retry := dispatch("ready", "")
	if retry.Turn != "ready" || retry.Conversation.ConversationStart != fresh.Conversation.ConversationStart || len(retry.Inputs) <= len(fresh.Inputs) || retry.Inputs[0].Seq != fresh.Inputs[0].Seq {
		t.Fatalf("setup lost its handoff: %+v", retry)
	}
	endTurn(t, s, ctx, sid, retry.Turn)
	if got, err := s.store.SessionConversation(ctx, sid); err != nil || got.Summary != "" || got.Recovery != "" {
		t.Fatalf("accepted handoff still pending: %+v %v", got, err)
	}
	if _, problem := s.SessionClear(ctx, owner, contract.SessionClearRequest{Session: sid}); problem != nil {
		t.Fatal(problem)
	}
	cleared, problem := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true})
	if problem != nil || !cleared.ComputeOnly || cleared.Fresh {
		t.Fatalf("compute-only=%t, legacy reset=%t: %v", cleared.ComputeOnly, cleared.Fresh, problem)
	}
}

func TestGovernedProfileEditsCheckTheProposedModel(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx, owner := r.actions.service, r.ctx, contract.Principal{Kind: contract.PrincipalOwner}
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: "s1", Profile: "glm"}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("allowed governed to legacy transition: %v", p)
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

func (r *gateRig) postForDispatch(id contract.EventID) {
	r.t.Helper()
	if _, err := r.st.Post(r.ctx, contract.Event{ID: id, Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: time.Now(), Body: contract.PostCreated{Text: string(id)}}, []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: "s1"}, Surface: contract.SurfaceSession, Wake: true, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}}); err != nil {
		r.t.Fatal(err)
	}
}

// A provider for an unrelated model still makes PiG consult the catalog.
// Until it loads, a local box must neither start a turn nor take new steers.
func TestColdCatalogReplaysOnlyCommittedInputs(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	r.actions.legacyFixture = true
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	s := r.actions.service
	next := New(r.st, nil, s.profiles, time.Now)
	next.providerGate.loading = &catalogLoad{done: make(chan struct{})}
	dispatch := func(service *Service, turn contract.TurnID, replay bool) store.SessionDispatch {
		t.Helper()
		start, err := service.engineEvent("r", contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		d, err := service.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", turn, start, replay, false, "")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	r.postForDispatch("initial")
	if idle := dispatch(next, "idle", true); idle.Turn != "" || len(idle.Inputs) != 0 {
		t.Fatalf("started before admission: %+v", idle)
	}
	first := dispatch(s, "first", false)
	r.postForDispatch("later")
	replay := dispatch(next, "resume", true)
	if first.Turn != "first" || len(first.Inputs) != 1 || replay.Turn != first.Turn || len(replay.Inputs) != 1 || replay.Inputs[0].Seq != first.Inputs[0].Seq {
		t.Fatalf("first: %+v, replay: %+v", first, replay)
	}
	next.providerGate.credentials = r.actions.credentials
	if _, err := next.providerGate.catalog(r.ctx); err != nil {
		t.Fatal(err)
	}
	if steer := dispatch(next, "warm", false); len(steer.Inputs) != 0 {
		t.Fatalf("steered a retired local turn: %+v", steer)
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

	dispatch := func(turn contract.TurnID, replay bool) (store.SessionDispatch, error) {
		t.Helper()
		start, err := s.engineEvent("r", contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		return s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s1", turn, start, replay, false, "")
	}
	r.postForDispatch("initial")
	first, err := dispatch("one", false)
	if err != nil || first.Turn != "one" || first.Conversation.Activation != original.Activation || len(first.Inputs) != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	_, attempt, err := r.st.BeginProviderSwitch(ctx, store.LegacyRoutes{}, contract.ProviderAnthropic, "b", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r.postForDispatch("later")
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

func TestSessionGateAccountRoundTripNeverResumesTheOldGeneration(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	ctx, s := r.ctx, r.actions.service
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	a := r.admit("s1")
	if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{Workspace: "same", ComputeOnly: true, Conversations: true}, ""); err != nil {
		t.Fatal(err)
	}
	when := time.Now()
	dispatch := func(turn contract.TurnID, live string) store.SessionDispatch {
		t.Helper()
		when = when.Add(time.Second)
		event := contract.Event{ID: contract.EventID("start-" + turn), Time: when, Room: "r", From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
		d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s1", turn, event, false, false, live)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	r.postForDispatch("old")
	first := dispatch("first", "")
	if first.Conversation.Activation != a.Activation {
		t.Fatalf("old binding: %+v", first)
	}
	ended := contract.Event{ID: "end", Time: when, Room: "r", From: boxCaller("s1"), Body: contract.TurnEnded{Session: "s1", Turn: first.Turn, Outcome: contract.TurnCompleted}}
	if err := r.st.EndTurn(ctx, "s1", contract.TurnOutputRequest{Turn: first.Turn, Outcome: contract.TurnCompleted}, ended); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate("b"); p != nil {
		t.Fatal(p)
	}
	r.postForDispatch("later")
	if d := dispatch("denied", first.Conversation.Generation); d.Turn != "" || d.Ask != nil || len(d.Inputs) != 0 {
		t.Fatalf("room-denied work dispatched: %+v", d)
	}
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	fresh := dispatch("second", first.Conversation.Generation)
	c := fresh.Conversation
	if fresh.Ask != nil || len(fresh.Inputs) != 1 || c.Activation.Account != "a" || c.Activation.Generation == a.Activation.Generation || c.Generation == first.Conversation.Generation || c.Summary != "" || !strings.Contains(c.Recovery, "Last turn: first") || c.Workspace != "same" {
		t.Fatalf("account round trip: %+v", fresh)
	}
}

func TestSessionListExplainsProviderHoldsWithoutRefreshing(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	list := func(id contract.SessionID, want string) int64 {
		t.Helper()
		page, p := s.SessionList(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.SessionListRequest{Room: "r"})
		if p != nil {
			t.Fatal(p)
		}
		for _, session := range page.Sessions {
			if session.ID == id {
				got := ""
				if w := session.Waiting; w != nil {
					if w.Kind != contract.WaitProvider {
						t.Fatalf("unexpected wait: %+v", w)
					}
					got = w.Label()
				}
				if got != want {
					t.Fatalf("%s: got %q want %q", id, got, want)
				}
				return page.Seq
			}
		}
		t.Fatal("session missing")
		return 0
	}
	activate := func(account contract.AccountID) {
		t.Helper()
		if _, p := r.activate(account); p != nil {
			t.Fatal(p)
		}
	}
	activate("b")
	activate("z")
	list("s1", "")
	wakeSession(t, s, ctx, "r", "s1")
	wakeSession(t, s, ctx, "r", "s3")
	list("s1", "room not allowed")
	list("s3", "choose provider")
	activate("a")
	list("s1", "box migration")
	if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{Workspace: "compute", Conversations: true, ComputeOnly: true}, ""); err != nil {
		t.Fatal(err)
	}
	list("s1", "")
	if err := r.st.SetSessionAccountPin(ctx, "s1", "b"); err != nil {
		t.Fatal(err)
	}
	list("s1", "account pin conflict")
	if err := r.st.SetSessionAccountPin(ctx, "s1", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.BeginProviderSwitch(ctx, store.LegacyRoutes{}, contract.ProviderAnthropic, "b", time.Now()); err != nil {
		t.Fatal(err)
	}
	seq := list("s1", "account switch")
	r.actions.modelsMu.Lock()
	r.actions.models = nil
	r.actions.modelsMu.Unlock()
	r.actions.credentials = func(context.Context) ([]model.Credential, error) {
		t.Error("a status read called the provider")
		return nil, nil
	}
	for range 2 {
		if got := list("s1", "account list"); got != seq {
			t.Fatalf("poll changed events from %d to %d", seq, got)
		}
	}
}

func TestProviderWaitTracksGovernedAgyQuotaWithoutAProxy(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	s.now = time.Now
	if err := s.store.AddAgyAccount(ctx, "acct", "fixture", s.now()); err != nil {
		t.Fatal(err)
	}
	storetest.Activate(t, s.store, contract.ProviderAgy, "acct")
	sid := startOn(t, s, room, "quota", "gem", "hermeslab")
	sqlExec(t, s.store, "UPDATE boxes SET state='ready' WHERE session=?", sid)
	if _, problem := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true}); problem != nil {
		t.Fatal(problem)
	}
	wakeSession(t, s, ctx, room, sid)
	start, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "limited", start, false, false, "")
	if err != nil || d.Turn != "limited" {
		t.Fatalf("dispatch: %+v %v", d, err)
	}
	if _, problem := s.TurnOutput(ctx, boxCaller(sid), contract.TurnOutputRequest{Turn: d.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 3600}); problem != nil {
		t.Fatal(problem)
	}
	check := func(want string) {
		t.Helper()
		page, p := s.SessionList(ctx, owner, contract.SessionListRequest{Room: room})
		if p != nil {
			t.Fatal(p)
		}
		for _, session := range page.Sessions {
			if session.ID == sid {
				got := ""
				if session.Waiting != nil {
					got = session.Waiting.Label()
				}
				if got != want {
					t.Fatalf("quota wait: %q, want %q", got, want)
				}
				return
			}
		}
		t.Fatal("missing session")
	}
	check("Antigravity quota")
	if err := s.store.ClearACPLimit(ctx, "acct", s.now()); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestProfileChangeWaitsForColdAccountCatalog(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	storetest.Activate(t, r.st, contract.ProviderAnthropic, "a")
	r.actions.credentials = func(context.Context) ([]model.Credential, error) { return nil, errors.New("fixture catalog offline") }
	_, p := r.actions.service.SessionSetProfile(r.ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.SessionSetProfileRequest{Session: "s3", Profile: "opus"})
	if p == nil || p.Code != contract.ErrUnavailable || !strings.Contains(p.Message, "retry") {
		t.Fatalf("cold profile move: %v", p)
	}
	if session, err := r.st.Session(r.ctx, "s3"); err != nil || session.Profile != "glm" {
		t.Fatalf("cold move committed: %+v %v", session, err)
	}
}
