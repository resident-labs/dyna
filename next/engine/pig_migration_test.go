package engine

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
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
			d, err := s.dispatchConversation(ctx, sid, "new", start, false, false, "")
			if err != nil || d.Turn != "new" || d.Conversation.Activation != activation || len(d.Inputs) != 1 || s.Stale(sid) {
				t.Fatalf("dispatch: %+v %v", d, err)
			}
		})
	}
}

func TestLocalPiGDrainsBeforeChangingProfile(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	r.admit("s3")
	wakeSession(t, s, ctx, "r", "s3")
	start, err := s.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.dispatchConversation(ctx, "s3", "local", start, false, false, "")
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
	wakeSession(t, s, ctx, "r", "s3")
	replay, err := s.dispatchConversation(ctx, "s3", "next", start, true, false, "")
	if err != nil || replay.Conversation != first.Conversation || len(replay.Inputs) != 1 || replay.Inputs[0].Seq != first.Inputs[0].Seq {
		t.Fatalf("drain: %+v %v", replay, err)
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
	s.store.SetTerminals(s.OpenTerminal)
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
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent',?,'','worker','running',1)`, sid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h.CloseTerminal()
	passLifecycle(t, s, ctx)
	if host.stops != 0 {
		t.Fatal("stopped with a running agent")
	}
	if err := s.store.EndAgent(ctx, sid, contract.AgentEndedRequest{ID: "agent", Outcome: contract.TurnCompleted}, s.now()); err != nil {
		t.Fatal(err)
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
		"crew":  `INSERT INTO workflow_runs(id,room,session,name,description,script,args,profiles,repo,commit_sha,image,state,started_at) VALUES('crew','r','s3','crew','','','','[]','','','','running',0)`,
		"inbox": `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('wf','r','s3','inbox','','',1,'','[]',1,'idle',0)`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			s, ctx := r.actions.service, r.ctx
			if _, p := r.activate("a"); p != nil {
				t.Fatal(p)
			}
			r.admit("s3")
			if err := r.st.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(stmt); return err }); err != nil {
				t.Fatal(err)
			}
			if _, p := s.SessionSetProfile(ctx, refreshOwner, contract.SessionSetProfileRequest{Session: "s3", Profile: "opus"}); p == nil || p.Code != contract.ErrConflict {
				t.Fatalf("moved a workflow: %v", p)
			}
			if _, p := s.ProfileRemove(ctx, refreshOwner, contract.ProfileRemoveRequest{Name: "glm", Replacement: "opus"}); p == nil || p.Code != contract.ErrConflict {
				t.Fatalf("moved a workflow by replacement: %v", p)
			}
		})
	}
}
