package engine

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

func TestAgentRuntimeBoundToItsAttempt(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "box")
	run := r.run(wf2OneShot).Run
	for _, server := range []contract.MCPAddRequest{{Name: "shared", Command: "server", Room: r.room}, {Name: "root", Command: "server", Room: r.room, RootOnly: true}} {
		if _, p := r.s.MCPAdd(r.ctx, ownerCaller, server); p != nil {
			t.Fatal(p)
		}
	}
	for _, readOnly := range []bool{true, false} {
		key := "writer"
		if readOnly {
			key = "reader"
		}
		agent := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Name = "review"
			req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/tree", ReadOnly: readOnly}
		}).Agent
		turn := contract.AgentTurn{ID: agent, Run: run, Node: key, Name: "review", Post: true, Persist: true, Tools: contract.AgentTools, Dir: "/tmp/tree", Profile: contract.WorkflowProfile{Name: "fast"}}
		if readOnly {
			turn.Tools = contract.AgentReadOnlyTools
		}
		c := private.Conversation{Session: r.child, Room: r.room, Workspace: "box", Generation: key, Agent: turn.Key(), Activation: private.Activation{Provider: contract.ProviderOpenAI, Account: "acct", Generation: 2}}
		binding := store.ConversationBinding{Harness: contract.HarnessPig, Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Activation: c.Activation}
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding); err != nil {
			t.Fatal(err)
		}
		hello, p := r.s.agentRuntimeHello(r.ctx, c)
		if p != nil || !hello.Agent || hello.Generation != key || hello.Root || hello.Workdir != turn.Dir || hello.Model.ID != "m" || hello.Advisor || hello.Discord {
			t.Fatalf("hello %+v %v", hello, p)
		}
		if (readOnly && len(hello.MCP) != 0) || (!readOnly && (len(hello.MCP) != 1 || hello.MCP[0] != "shared")) {
			t.Fatalf("MCP %v", hello.MCP)
		}
		pin := private.Pin{Turn: contract.TurnID(agent)}
		if p := r.s.checkAgentConversation(r.ctx, c, pin); p != nil {
			t.Fatal(p)
		}
		for _, other := range []private.Pin{{Turn: "parent"}, {Turn: pin.Turn, Delivery: 1}, {Output: pin.Turn}, {Handoff: "handoff"}} {
			if p := r.s.checkAgentConversation(r.ctx, c, other); p == nil {
				t.Fatalf("accepted %+v", other)
			}
		}
		stale := c
		stale.Activation.Generation++
		if p := r.s.checkAgentConversation(r.ctx, stale, pin); p == nil {
			t.Fatal("other activation")
		}
		scope, p := r.s.agentToolScope(r.ctx, c, pin.Turn)
		if p != nil || scope.Agent != agent || scope.Dir != turn.Dir || !scope.Worker || scope.ReadOnly != readOnly {
			t.Fatalf("scope %+v %v", scope, p)
		}
		r.nodeEnd(run, key, contract.Workflow2NodeDone, `"ok"`)
		if p := r.s.checkAgentConversation(r.ctx, c, pin); p == nil {
			t.Fatal("ended node")
		}
	}
}
