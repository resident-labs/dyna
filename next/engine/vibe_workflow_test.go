package engine

import (
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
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
}
