package engine

import (
	"context"
	"errors"
	"testing"
	"time"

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
		binding := store.Admission{Profile: "fast", Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Activation: c.Activation}
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding, 0); err != nil {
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

func TestAgentRelayReturnsOnlyItsOwnResultAndStopsOnDisconnect(t *testing.T) {
	for _, drop := range []bool{false, true} {
		r := newAdvisorRig(t)
		turn := r.ask(r.ctx, "call")
		answered := make(chan contract.AgentEndedRequest, 1)
		target := runtimeTarget{serve: func(ctx context.Context, in <-chan contract.BoxMessage) error {
			if got := (<-in).Body.(contract.AgentTurn); got.ID != turn.ID {
				t.Errorf("turn %+v", got)
			}
			if drop {
				return errors.New("disconnected")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case msg := <-in:
				if steer := msg.Body.(contract.Workflow2Steer); steer.Text != "new input" {
					t.Errorf("steer %+v", steer)
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case msg := <-in:
				if stop := msg.Body.(contract.AgentStop); stop.ID != turn.ID {
					t.Errorf("stop %+v", stop)
				}
			}
			_, p := r.s.AgentEnded(ctx, asSession(r.root), contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Final: "partial"})
			if p != nil {
				t.Error(p)
			}
			<-ctx.Done()
			return ctx.Err()
		}}
		ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
		go func() { answered <- r.s.runRemoteAgent(ctx, asSession(r.root), turn, target) }()
		select {
		case msg := <-r.channel.Agents():
			if msg.Body.(contract.AgentReady).ID != turn.ID {
				t.Fatal("wrong relay")
			}
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}
		if !drop {
			steer := contract.AgentControlRequest{ID: turn.ID, Text: "new input"}
			if _, p := r.s.AgentControl(ctx, asSession(r.child), steer); p == nil {
				t.Fatal("other session steered")
			}
			if _, p := r.s.AgentControl(ctx, asSession(r.root), steer); p != nil {
				t.Fatal(p)
			}
			if _, p := r.s.AgentControl(ctx, asSession(r.root), contract.AgentControlRequest{ID: turn.ID, Stop: true}); p != nil {
				t.Fatal(p)
			}
		}
		got := <-answered
		cancel()
		r.result()
		if got.Abandoned != drop || !drop && got.Final != "partial" || r.s.agents.relay(turn.ID) != nil {
			t.Fatalf("relay %+v", got)
		}
	}
}
