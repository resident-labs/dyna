package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestVibeWorkflowOnGovernedPiGUsesOwnActivationAndRegisteredGrant(t *testing.T) {
	r := newWF2Rig(t)
	cfg, err := loadAgyProfiles(t, `{
  "test":{"provider":"openai","model":"m","allowedModels":["m"],"thinking":"low"},
  "fast":{"provider":"mistral","harness":"vibe","model":"mistral-large-4-0","allowedModels":["mistral-large-4-0"],"thinking":"native"}
 }`)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = cfg
	r.agentWorkspace(r.child, "compute", "")
	activateTestModel(t, r.s)
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2Inbox}); p == nil || p.Code != contract.ErrUnavailable {
		t.Fatal("inactive Vibe admitted", p)
	}
	if err := r.st.AddVibeAccount(r.ctx, "vibe_test", "fixture", time.Now()); err != nil {
		t.Fatal(err)
	}
	active := storetest.Activate(t, r.st, contract.ProviderVibe, "vibe_test")
	run := r.run(wf2Inbox).Run
	r.drain()
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	if models, err := r.s.AllowedModels(r.ctx, session); err != nil || !slices.Equal(models, []string{"m"}) {
		t.Fatalf("ACP models leaked to compute: %v, %v", models, err)
	}
	started := r.nodeStart(run, "read", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Name = "reader"
		req.Grant = &contract.Workflow2AgentGrant{ReadOnly: true, Cwd: "/tmp/test"}
	})
	req := contract.AgentDispatchRequest{Workspace: "compute", Turn: contract.AgentTurn{ID: started.Agent, Name: "reader", Run: run, Node: "read", Tools: contract.AgentTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}}
	if _, p := r.s.admitAgent(r.ctx, session, req, "escalated"); p == nil {
		t.Fatal("accepted unregistered tools")
	}
	req.Turn.Tools = contract.AgentReadOnlyTools
	c, p := r.s.admitAgent(r.ctx, session, req, "allowed")
	if p != nil || c.Harness != contract.HarnessVibe || c.Activation != active || c.Model.ID != "mistral-large-4-0" || c.ToolPolicy != "workflow-read" {
		t.Fatal(c, p)
	}
	if _, p := r.s.admitAgent(r.ctx, session, req, "replay"); p == nil {
		t.Fatal("duplicate admitted")
	}

	// The isolated agent, not its PiG parent, exhausted its account.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := api.New(newBoxService(r.s), nil)
	server.SetConversations(r.s)
	handler := server.Conversation(r.s.runtimeTarget(session, req.Turn.Key(), c).binding, nil, func() {})
	relay, _, p := r.s.relays.join(ctx, ctx, r.child, started.Agent, store.AgentAttempt{})
	if p != nil {
		t.Fatal(p)
	}
	defer relay.cancel()
	relay.provider, relay.launched = true, true
	end := contract.AgentEndedRequest{ID: started.Agent, Outcome: contract.TurnFailed, Error: "out of allowance", ModelRetryAfterSeconds: 3600}
	body, err := json.Marshal(end)
	if err != nil {
		t.Fatal(err)
	}
	ack := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", "/v1/agent.ended", bytes.NewReader(body)))
		ack <- w
	}()
	select {
	case <-r.channel.ComputeWake():
		jobs := r.takeAgentJobs(ctx)
		if _, p := r.s.ComputeAnswer(ctx, r.owner, contract.ComputeAnswerRequest{ID: jobs.ID, Workspace: jobs.Workspace}); p != nil {
			t.Fatal(p)
		}
	case w := <-ack:
		t.Fatal(w.Code, w.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if w := <-ack; w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	// The first result survives a repeated delivery, even before compute
	// collects it. No second notice or retry should be created.
	if _, p := r.s.AgentEnded(ctx, r.owner, end); p != nil {
		t.Fatal("late ACK", p)
	}
	select {
	case got := <-relay.ended:
		if got.Outcome != end.Outcome || got.Error != end.Error || got.ModelRetryAfterSeconds != 0 {
			t.Fatal("changed workflow failure", got)
		}
	default:
		t.Fatal("lost workflow failure")
	}
	limits, err := r.st.ACPLimits(ctx, r.now())
	if err != nil || len(limits) != 1 || !limits[active.Account].NoticePending || rows(t, r.st, "SELECT count(*) FROM events WHERE type='notice.posted' AND json_extract(body,'$.text') LIKE 'Vibe quota reached%'") != 0 {
		t.Fatal("wrong quota hold", limits, err)
	}
	next := r.nodeStart(run, "next", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Name = "reader2"
		req.Grant = &contract.Workflow2AgentGrant{ReadOnly: true, Cwd: "/tmp/test"}
	})
	req.Turn.ID, req.Turn.Name, req.Turn.Node = next.Agent, "reader2", "next"
	if _, p := r.s.admitAgent(ctx, session, req, "held"); p == nil || !strings.Contains(p.Message, "quota reached") {
		t.Fatal("admitted under quota hold", p)
	}
	if err := r.st.ClearACPLimit(ctx, active.Account, r.now()); err != nil {
		t.Fatal(err)
	}
	if _, p := r.s.admitAgent(ctx, session, req, "resumed"); p != nil {
		t.Fatal(p)
	}
}
