package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store/storetest"
	"github.com/resident-labs/dyna/harness/testutil"
)

func TestLocalPiGMigratesOnReconnectOrStoppedStart(t *testing.T) {
	for _, initial := range []string{"reconnect", "stopped"} {
		t.Run(initial, func(t *testing.T) {
			s, host, room, sid, ctx := staleSession(t)
			old, err := s.store.Session(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			if initial == "stopped" {
				if _, err := s.store.StopStale(ctx, []contract.SessionID{sid}); err != nil {
					t.Fatal(err)
				}
				passLifecycle(t, s, ctx)
			}
			activation := activateTestModel(t, s)
			// A new engine has no refresh marks. A reconnect is not a new hello.
			s = New(s.store, host, s.profiles, s.now)
			s.SetBinary(newBinary)
			s.providerGate.credentials = func(context.Context) ([]model.Credential, error) {
				return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: []string{"model"}}}, nil
			}
			wakeSession(t, s, ctx, room, sid)
			if initial == "reconnect" {
				turns, disconnect := connectBox(t, s, ctx, sid, newBinary)
				waitWant(t, s, ctx, sid, "stop")
				passLifecycle(t, s, ctx)
				disconnect()
				select {
				case turn := <-turns:
					t.Fatalf("local turn: %+v", turn)
				default:
				}
			}
			passLifecycle(t, s, ctx)
			if host.stops != 1 || host.starts != 1 || len(host.removed) != 0 {
				t.Fatalf("lifecycle: %+v", host)
			}
			hello, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{ComputeOnly: true, Conversations: true, Workspace: "new-process"})
			if p != nil || !hello.ComputeOnly || hello.Harness != "" || hello.Box != old.Box {
				t.Fatalf("hello: %+v %v", hello, p)
			}
			start, err := s.engineEvent(room, contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			start.Time = start.Time.Add(time.Second)
			d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "new", start, false, false, "")
			if err != nil || d.Turn != "new" || d.Conversation.Activation != activation || len(d.Inputs) != 1 || s.Stale(sid) {
				t.Fatalf("dispatch: %+v %v", d, err)
			}
		})
	}
}

func TestLocalPiGDrainsBeforeChangingProfile(t *testing.T) {
	r := newGateRig(t, strings.Replace(gateProfiles, `"glm": {`, `"glm": {"accountProvider":"opencode-go",`, 1))
	s, ctx := r.actions.service, r.ctx
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	r.actions.legacyFixture = true
	r.admit("s3")
	wakeSession(t, s, ctx, "r", "s3")
	start, err := s.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s3", "local", start, false, false, "")
	if err != nil || first.Turn != "local" {
		t.Fatalf("local: %+v %v", first, err)
	}
	change := func() *contract.Error {
		_, p := s.SessionSetProfile(ctx, refreshOwner, contract.SessionSetProfileRequest{Session: "s3", Profile: "opus"})
		return p
	}
	if err := r.st.SetSessionAccountPin(ctx, "s3", "z"); err != nil {
		t.Fatal(err)
	}
	if p := change(); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("dropped running pin: %v", p)
	}
	if err := r.st.SetSessionAccountPin(ctx, "s3", ""); err != nil {
		t.Fatal(err)
	}
	if p := change(); p != nil {
		t.Fatal(p)
	}
	current, err := r.st.Session(ctx, "s3")
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := s.AllowedModels(ctx, current)
	if err != nil || !slices.Contains(allowed, "glm-5.3") {
		t.Fatalf("legacy route: %v %v", allowed, err)
	}
	if _, p := s.ProfileRemove(ctx, refreshOwner, contract.ProfileRemoveRequest{Name: "glm"}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("removed the draining model's provider alias: %v", p)
	}
	refused(t, second(r.grant("s3", nil, "glm-5.3")), "runtime_inactive")
	wakeSession(t, s, ctx, "r", "s3")
	replay, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s3", "next", start, true, false, "")
	if err != nil || replay.Conversation != first.Conversation || len(replay.Inputs) != 1 || replay.Inputs[0].Seq != first.Inputs[0].Seq {
		t.Fatalf("drain: %+v %v", replay, err)
	}
	// A hold has no activation, but must not steer the waiting command into
	// the old local turn or ask a new process to run a held profile.
	if err := s.addons.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	handle, problem := s.lockSession(ctx, "s3")
	if problem != nil {
		t.Fatal(problem)
	}
	handle.SetChannel(live.NewChannel(func() {}))
	handle.Unlock()
	held, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s3", "held", start, true, false, "")
	if err != nil || held.Conversation != first.Conversation || len(held.Inputs) != 1 || held.Inputs[0].Seq != first.Inputs[0].Seq || !s.Stale("s3") {
		t.Fatalf("held drain: %+v %v", held, err)
	}
}

func TestLocalPiGWaitsForTheLastHolder(t *testing.T) {
	s, host, room, sid, ctx := staleSession(t)
	turn := openTurn(t, s, ctx, room, sid, "local")
	endTurn(t, s, ctx, sid, turn, testJob)
	activateTestModel(t, s)
	s.providerGate.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: []string{"model"}}}, nil
	}
	if _, err := s.providerGate.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	h, p := s.createSession(ctx, sid)
	if p != nil || !h.OpenTerminal() {
		t.Fatal(p)
	}
	turns, disconnect := connectBox(t, s, ctx, sid, newBinary)
	defer disconnect()
	wakeSession(t, s, ctx, room, sid)
	testutil.Eventually(t, 5*time.Second, "migration mark", func() bool { return s.Stale(sid) })
	passLifecycle(t, s, ctx)
	if host.stops != 0 {
		t.Fatal("stopped with a job and terminal")
	}
	if _, p := s.ShellJobEnded(ctx, boxCaller(sid), contract.ShellJobEndedRequest{Job: testJob, End: jobExited, Silent: true}); p != nil {
		t.Fatal(p)
	}
	passLifecycle(t, s, ctx)
	if host.stops != 0 {
		t.Fatal("stopped with a terminal")
	}
	sqlExec(t, s.store, `INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent',?,'','worker','running',1)`, sid)
	h.CloseTerminal()
	passLifecycle(t, s, ctx)
	if host.stops != 0 {
		t.Fatal("stopped with a running agent")
	}
	if changed, err := s.store.EndAgent(ctx, sid, contract.AgentEndedRequest{ID: "agent", Outcome: contract.TurnCompleted}, s.now()); err != nil || !changed {
		t.Fatalf("end agent: changed=%v err=%v", changed, err)
	}
	passLifecycle(t, s, ctx)
	disconnect()
	if host.stops != 1 {
		t.Fatalf("stops=%d", host.stops)
	}
	select {
	case turn := <-turns:
		t.Fatalf("started on local PiG: %+v", turn)
	default:
	}
}

func TestLocalPiGRefusesLiveWorkflows(t *testing.T) {
	for name, stmt := range map[string]string{
		"one-shot": `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('wf','r','s3','run','','',1,'','[]',0,'running',0)`,
		"inbox":    `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('wf','r','s3','inbox','','',1,'','[]',1,'idle',0)`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			s, ctx := r.actions.service, r.ctx
			if _, p := r.activate("a"); p != nil {
				t.Fatal(p)
			}
			r.admit("s3")
			sqlExec(t, r.st, stmt)
			if _, p := s.SessionSetProfile(ctx, refreshOwner, contract.SessionSetProfileRequest{Session: "s3", Profile: "opus"}); p == nil || p.Code != contract.ErrConflict {
				t.Fatalf("moved a workflow: %v", p)
			}
			if _, p := s.ProfileRemove(ctx, refreshOwner, contract.ProfileRemoveRequest{Name: "glm", Replacement: "opus"}); p == nil || p.Code != contract.ErrConflict {
				t.Fatalf("moved a workflow by replacement: %v", p)
			}
		})
	}
}

func TestLocalPiGEditChecksRolesOfIdleWorkflows(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	r.admit("s3")
	profile := contract.Profile{Name: "role", Provider: contract.ModelProviderOpenAI, Model: "glm-5.3", AllowedModels: []string{"glm-5.3"}, Thinking: contract.ThinkingLow}
	if _, p := s.ProfileSet(ctx, refreshOwner, contract.ProfileSetRequest{Create: true, Profile: profile}); p != nil {
		t.Fatal(p)
	}
	sqlExec(t, r.st, `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('wf','r','s3','inbox','','',1,'','["role"]',1,'idle',0)`)
	profile.Provider, profile.Model, profile.AllowedModels = contract.ModelProviderAnthropic, "claude-opus", []string{"claude-opus"}
	if _, p := s.ProfileSet(ctx, refreshOwner, contract.ProfileSetRequest{Profile: profile}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("moved the idle role: %v", p)
	}
	sqlExec(t, r.st, `UPDATE wf_runs SET state='done' WHERE id='wf'`)
	profile.Name = "glm"
	_, disconnect := connectBox(t, s, ctx, "s3", newBinary)
	defer disconnect()
	if _, p := s.ProfileSet(ctx, refreshOwner, contract.ProfileSetRequest{Profile: profile}); p != nil {
		t.Fatal(p)
	}
	waitWant(t, s, ctx, "s3", "stop")
	if rows(t, r.st, `SELECT count(*) FROM deliveries WHERE to_id='s3' AND wake=1`) != 0 {
		t.Fatal("edit woke an idle box")
	}
}

func TestLocalPiGQuietStopSkipsGovernedCompaction(t *testing.T) {
	s, _, _, sid, ctx := quietSession(t, 0)
	handle, problem := s.lockSession(ctx, sid)
	if problem != nil {
		t.Fatal(problem)
	}
	handle.SetChannel(live.NewChannel(func() {}))
	handle.Unlock()
	activateTestModel(t, s)
	s.providerGate.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: []string{"model"}}}, nil
	}
	if _, err := s.providerGate.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	if s.CompactBeforeStop(ctx, sid) {
		t.Fatal("asked a governed model to compact on legacy PiG")
	}
}

func TestLocalPiGMigratesDirectlyToGovernedAgy(t *testing.T) {
	r := newGateRig(t, strings.Replace(gateProfiles, `"glm":`, `"gem":{"provider":"google","model":"gemini-3.8-flash","allowedModels":["gemini-3.8-flash"],"thinking":"low","harness":"agy"},"glm":`, 1))
	s, ctx := r.actions.service, r.ctx
	turn := openTurn(t, s, ctx, "r", "s3", "previous")
	endTurn(t, s, ctx, "s3", turn, testJob)
	if err := r.st.AddAgyAccount(ctx, "fixture", "fixture", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddHost(ctx, box.Host{Name: "host", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	storetest.Activate(t, r.st, contract.ProviderAgy, "fixture")
	response, p := s.SessionSetProfile(ctx, refreshOwner, contract.SessionSetProfileRequest{Session: "s3", Profile: "gem"})
	if p != nil || !strings.Contains(response.Notice, "1 shell job ends") {
		t.Fatalf("profile change: %+v %v", response, p)
	}
	_, disconnect := connectBox(t, s, ctx, "s3", newBinary)
	testutil.Eventually(t, 5*time.Second, "migration while busy", func() bool { return s.Stale("s3") })
	if boxWant(t, s, ctx, "s3") != "run" {
		t.Fatal("interrupted job")
	}
	disconnect()
	// Restart after the refresh was requested but before a new process said hello.
	s = New(r.st, nil, s.profiles, s.now)
	s.providerGate.credentials = r.actions.credentials
	if _, err := s.providerGate.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	_, disconnect = connectBox(t, s, ctx, "s3", newBinary)
	testutil.Eventually(t, 5*time.Second, "migration after restart", func() bool { return s.Stale("s3") })
	if _, p := s.ShellJobEnded(ctx, boxCaller("s3"), contract.ShellJobEndedRequest{Job: testJob, End: jobExited, Silent: true}); p != nil {
		t.Fatal(p)
	}
	if err := s.applyUpdate(ctx, r.sessions["s3"], "governed-pig"); err != nil {
		t.Fatal(err)
	}
	waitWant(t, s, ctx, "s3", "stop")
	disconnect()
	hello, p := s.BoxHello(ctx, boxCaller("s3"), contract.BoxHelloRequest{ComputeOnly: true, Conversations: true, Workspace: "new"})
	if p != nil || !hello.ComputeOnly {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}
}
