package engine

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

func (r *treeRig) agentWorkspace(session contract.SessionID, workspace string, harness contract.Harness) {
	r.t.Helper()
	s, err := r.st.Session(r.ctx, session)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.NoteBoxHello(r.ctx, s.Box, contract.BoxHelloRequest{Workspace: workspace, Conversations: true, ComputeOnly: harness == ""}, harness); err != nil {
		r.t.Fatal(err)
	}
}

func TestWorkflowAgentDispatchUsesRegisteredRightsAndOwnActivation(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "box", "")
	activateTestModel(t, r.s, crewFastModel, crewDeepModel)
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := r.run(wf2OneShot).Run
	binding := store.Admission{Revision: snapshot.Revision, Profile: "fast", Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "fast"}, Activation: private.Activation{Provider: contract.ProviderOpenAI, Account: "one", Generation: 1}}
	var previous string
	for i, step := range []struct {
		key      string
		readOnly bool
		change   func()
		fresh    bool
	}{
		{"first", true, func() {}, true},
		{"again", true, func() {}, false},
		{"window", true, func() { binding.Model.ContextWindow = 1_000_000 }, false},
		{"model", true, func() { binding.Model.ID = "other" }, true},
		{"account", true, func() { binding.Activation.Account = "two"; binding.Activation.Generation++ }, true},
		{"back", true, func() { binding.Activation.Account = "one"; binding.Activation.Generation++ }, true},
		{"write", false, func() {}, true},
	} {
		step.change()
		started := r.nodeStart(run, step.key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Name = "reader"
			req.Grant = &contract.Workflow2AgentGrant{ReadOnly: step.readOnly, Cwd: "/tmp/test"}
		})
		turn := contract.AgentTurn{ID: started.Agent, Name: "reader", Run: run, Node: step.key, Tools: contract.AgentTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}
		if step.readOnly {
			turn.Tools = contract.AgentReadOnlyTools
		}
		dispatch := func(turn contract.AgentTurn) (store.Conversation, error) {
			return r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: "box", Turn: turn}, step.key, binding, contract.HarnessPig, 0, r.now())
		}
		if i == 0 {
			for _, change := range []func(*contract.AgentTurn){func(t *contract.AgentTurn) { t.Tools = contract.AgentTools },
				func(t *contract.AgentTurn) { t.Run = "other" },
				func(t *contract.AgentTurn) { t.Post = false },
				func(t *contract.AgentTurn) { t.Turn = "other" },
				func(t *contract.AgentTurn) { t.Delivery = 1 },
				func(t *contract.AgentTurn) { t.Conversation = &contract.ConversationStart{Generation: "old"} },
				func(t *contract.AgentTurn) { t.Dir = "/tmp/other" },
				func(t *contract.AgentTurn) { t.Profile.Name = "deep" },
				func(t *contract.AgentTurn) { t.Node = "other" },
				func(t *contract.AgentTurn) { t.Name = "other" }} {
				other := turn
				change(&other)
				if _, err := dispatch(other); err == nil {
					t.Fatalf("accepted %+v", other)
				}
			}
		}
		c, err := dispatch(turn)
		if err != nil || c.Model != binding.Model || (previous != c.Generation) != step.fresh || (c.Recovery != "") != (i != 0 && step.fresh) || c.Turn != contract.TurnID(turn.ID) || turn.Key() == "reader" {
			t.Fatalf("%s: %+v %v", step.key, c, err)
		}
		if n, err := r.st.AgentWorkOn(r.ctx, contract.ProviderOpenAI); n != 1 || err != nil {
			t.Fatalf("active agent count=%d: %v", n, err)
		}
		previous = c.Generation
		r.joinAgentCompute(r.ctx, contract.AgentEndedRequest{ID: started.Agent, Outcome: contract.TurnCompleted}, "box")
		r.nodeEnd(run, step.key, contract.Workflow2NodeDone, `"good"`)
		if n, err := r.st.AgentWorkOn(r.ctx, contract.ProviderOpenAI); n != 0 || err != nil {
			t.Fatalf("idle agent count=%d: %v", n, err)
		}
	}
}

func TestAWorkflowAttemptRegisteredByALegacyBoxGetsItsFirstGrantOnce(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "box", contract.HarnessPig)
	run := r.run(wf2OneShot).Run
	register := func(grant *contract.Workflow2AgentGrant) contract.AgentID {
		return r.nodeStart(run, "legacy", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) { req.Name = "reader"; req.Grant = grant }).Agent
	}
	agent := register(nil)
	turn := contract.AgentTurn{ID: agent, Name: "reader", Run: run, Node: "legacy", Tools: contract.AgentReadOnlyTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}
	dispatch := func() error {
		_, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: "box", Turn: turn}, "test", store.Admission{Profile: "fast"}, contract.HarnessPig, 0, r.now())
		return err
	}
	if err := dispatch(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old registration has a grant: %v", err)
	}
	if register(&contract.Workflow2AgentGrant{ReadOnly: true, Cwd: turn.Dir}) != agent || register(&contract.Workflow2AgentGrant{}) != agent {
		t.Fatal("attempt replaced")
	}
	if err := dispatch(); err != nil {
		t.Fatalf("restored reader could not dispatch: %v", err)
	}
	turn.Tools = contract.AgentTools
	if err := dispatch(); err == nil {
		t.Fatal("a second registration widened the grant")
	}
}
