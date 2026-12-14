package engine

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestAgentRuntimeBoundToItsAttempt(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "box", "")
	activation := activateTestModel(t, r.s, crewFastModel, crewDeepModel)
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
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
		c := private.Conversation{Session: r.child, Room: r.room, Workspace: "box", Generation: key, Agent: turn.Key(), Activation: activation, Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}}
		binding := store.Admission{Profile: "fast", Model: c.Model, Activation: c.Activation, Revision: snapshot.Revision}
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding, contract.HarnessPig, 0); err != nil {
			t.Fatal(err)
		}
		hello, p := r.s.RuntimeHello(r.ctx, c)
		if p != nil || !hello.Agent || hello.Generation != key || hello.Root || hello.Workdir != turn.Dir || hello.Model.ID != "m" || hello.Discord {
			t.Fatalf("hello %+v %v", hello, p)
		}
		if (readOnly && len(hello.MCP) != 0) || (!readOnly && (len(hello.MCP) != 1 || hello.MCP[0] != "shared")) {
			t.Fatalf("MCP %v", hello.MCP)
		}
		pin := private.Pin{Turn: contract.TurnID(agent)}
		if p := r.s.CheckConversation(r.ctx, c, pin); p != nil {
			t.Fatal(p)
		}
		// A room MCP call is the grant's alone: a reader has none, and a writer never the root's. Neither reaches the box.
		refused := []string{"root"}
		if readOnly {
			refused = append(refused, "shared")
		}
		for _, server := range refused {
			if _, p := r.s.Compute(r.ctx, c, contract.ComputeCall{Turn: pin.Turn, MCP: &contract.ComputeMCP{Server: server, Body: []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)}}); p == nil || p.Code != contract.ErrForbidden {
				t.Fatalf("%s MCP: %v", server, p)
			}
		}
		if n := r.s.computePending(r.child); n != 0 {
			t.Fatalf("%d MCP calls went to compute", n)
		}
		for _, other := range []private.Pin{{Turn: "parent"}, {Turn: pin.Turn, Delivery: 1}, {Output: pin.Turn}, {Handoff: "handoff"}} {
			if p := r.s.CheckConversation(r.ctx, c, other); p == nil {
				t.Fatalf("accepted %+v", other)
			}
		}
		for _, change := range []func(*private.Conversation){
			func(c *private.Conversation) { c.Activation.Generation++ },
			func(c *private.Conversation) { c.Model.ID = "another" },
			func(c *private.Conversation) { c.Model.Provider = contract.ModelProviderAnthropic },
			func(c *private.Conversation) { c.Workspace = "another" },
			func(c *private.Conversation) { c.Agent = "another" },
			func(c *private.Conversation) { c.Room = "another" },
			func(c *private.Conversation) { c.Generation = "another" },
		} {
			stale := c
			change(&stale)
			if p := r.s.CheckConversation(r.ctx, stale, pin); p == nil {
				t.Fatalf("accepted %+v", stale)
			}
		}
		scope, p := r.s.agentToolScope(r.ctx, c, pin.Turn)
		if p != nil || scope.Agent != agent || scope.Dir != turn.Dir || !scope.Worker || !slices.Equal(scope.Tools, turn.Tools) {
			t.Fatalf("scope %+v %v", scope, p)
		}
		if !readOnly {
			// A replacement box cannot confirm the old agent's effects. Do not
			// ask it for a snapshot or accept a successful terminal result.
			r.agentWorkspace(r.child, "replacement", "")
			if _, p := r.s.AgentEnded(r.ctx, r.owner, contract.AgentEndedRequest{ID: agent, Outcome: contract.TurnCompleted}); p == nil || p.Code != contract.ErrUnavailable {
				t.Fatalf("clean settlement after replacement: %v", p)
			}
			if _, p := r.s.AgentEnded(r.ctx, r.owner, contract.AgentEndedRequest{ID: agent, Outcome: contract.TurnStopped, Abandoned: true}); p != nil {
				t.Fatal(p)
			}
			a, err := r.st.Agent(r.ctx, agent)
			if err != nil || a.State != string(contract.TurnFailed) || r.s.computePending(r.child) != 0 {
				t.Fatalf("replacement: %+v %v", a, err)
			}
		}
		r.nodeEnd(run, key, contract.Workflow2NodeDone, `"ok"`)
		if p := r.s.CheckConversation(r.ctx, c, pin); p == nil {
			t.Fatal("ended node")
		}
	}
}

func TestAgentRelayReturnsOnlyItsOwnResultAndStopsOnNativeLoss(t *testing.T) {
	for _, drop := range []bool{false, true} {
		r := newWF2Rig(t)
		run := r.run(wf2OneShot).Run
		started := r.nodeStart(run, "task", contract.Workflow2Agent)
		r.boxGets()
		turn := contract.AgentTurn{ID: started.Agent, Run: run, Node: "task", TimeoutMS: 1000}
		answered := make(chan contract.AgentEndedRequest, 1)
		attached := make(chan struct{})
		links := 0
		target := runtimeTarget{serve: func(ctx context.Context, in <-chan contract.BoxMessage) error {
			links++
			if links == 1 {
				return errors.New("could not confirm provider container presence")
			}
			if links > 2 {
				return providerhost.ErrConversationLost
			}
			if got := (<-in).Body.(contract.AgentTurn); got.ID != turn.ID {
				t.Errorf("turn %+v", got)
			}
			close(attached)
			if drop {
				return providerhost.ErrDisconnected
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
			_, p := r.s.AgentEnded(ctx, r.owner, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Final: "partial"})
			if p != nil {
				t.Error(p)
			}
			return errors.New("worker observed terminal ack")
		}}
		ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
		relay, _, _ := r.s.relays.join(ctx, ctx, r.child, turn.ID, [32]byte{}, false)
		go func() {
			result := r.s.runRemoteAgent(relay, r.owner, turn, target)
			r.s.relays.finish(relay, contract.AgentDispatchResponse{Result: &result}, nil)
			answered <- result
		}()
		select {
		case <-r.channel.AgentReadyWake():
			if !drop && !r.s.relays.ready(r.child)[turn.ID] {
				t.Fatal("wrong relay")
			}
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}
		if !drop {
			// Ready allows queued controls even before the first launch.
			// This case needs a live worker to receive the ordered stop.
			select {
			case <-attached:
			case <-ctx.Done():
				cancel()
				t.Fatal(ctx.Err())
			}
			steer := contract.AgentControlRequest{ID: turn.ID, Text: "new input"}
			if _, p := r.s.AgentControl(ctx, asSession(r.lead), steer); p == nil {
				t.Fatal("other session steered")
			}
			if _, p := r.s.AgentControl(ctx, r.owner, steer); p != nil {
				t.Fatal(p)
			}
			if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: turn.ID, Stop: true}); p != nil {
				t.Fatal(p)
			}
		}
		got := <-answered
		cancel()

		if got.Abandoned != drop || !drop && (got.Final != "partial" || links != 2) || drop && links != 3 || r.s.relays.relay(turn.ID) != relay {
			t.Fatalf("relay %+v after %d links", got, links)
		}
	}
}

func TestAgyRolesRequireAnActiveRuntimeAndComputeOnlyWorkspace(t *testing.T) {
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	script := `export const meta={name:'isolate',profiles:['gem']}
return await agent('read')`
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script}); p == nil {
		t.Fatal("an agy host enabled a workflow")
	}
	if err := r.st.AddAgyAccount(r.ctx, "test-account", "fixture", r.now()); err != nil {
		t.Fatal(err)
	}
	storetest.EngineObserver(t, r.st, "host")
	activation := storetest.Activate(t, r.st, contract.ProviderAgy, "test-account")
	r.exec("UPDATE sessions SET profile='gem' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "ws", "")
	run := r.run(script).Run
	started := r.nodeStart(run, "test", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Profile = "gem"
		req.Name = "agent"
		req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/tree", ReadOnly: true}
	})
	turn := contract.AgentTurn{ID: started.Agent, Run: run, Node: "test", Profile: contract.WorkflowProfile{Name: "gem"}, Post: true, Name: "agent", Persist: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/tree"}
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	admit := func() (store.Conversation, *contract.Error) {
		return r.s.admitAgent(r.ctx, session, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}, "gen")
	}
	r.agentWorkspace(r.child, "ws", contract.HarnessPig)
	if _, p := admit(); p == nil {
		t.Fatal("governed role in a legacy box")
	}
	r.agentWorkspace(r.child, "ws", "")
	bound, p := admit()
	if p != nil || bound.Activation != activation || bound.Harness != contract.HarnessAgy || bound.ToolPolicy != "workflow-read" {
		t.Fatalf("binding %+v %v", bound, p)
	}
	if _, p := admit(); p == nil {
		t.Fatal("replayed a dispatched agent turn")
	}
	if _, err := r.st.HoldActivation(r.ctx, activation, "test", r.now()); err != nil {
		t.Fatal(err)
	}
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script}); p == nil {
		t.Fatal("offered a held ACP role")
	}
	// There is no live relay and even the original provider is now held.
	// A retry reports interruption, not a fresh admission or guessed replay.
	if _, p := r.s.AgentDispatch(r.ctx, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("dispatch without relay: %v", p)
	}
	// The persisted attempt is still enough to join its compute and retire it.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true}, "ws")
	if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandoned agent binding: %v", err)
	}
	if _, p := r.s.AgentDispatch(ctx, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("settled attempt without relay or binding: %v", p)
	}
}

func (r *wf2Rig) takeAgentJobs(ctx context.Context) contract.ComputeCall {
	r.t.Helper()
	pending := r.s.queuedCompute(r.child, r.channel)
	if len(pending) != 1 || !r.s.takeCompute(ctx, r.child, r.channel, pending[0]) || !pending[0].call.Jobs {
		r.t.Fatalf("expected one jobs barrier: %+v", pending)
	}
	return pending[0].call
}

// Even when the dispatching engine is gone, completion must join this
// attempt's calls, not its parent's. The answer is not a session job snapshot.
func (r *wf2Rig) joinAgentCompute(ctx context.Context, ended contract.AgentEndedRequest, workspace string) {
	r.t.Helper()
	done := make(chan *contract.Error, 1)
	go func() { _, p := r.s.AgentEnded(ctx, r.owner, ended); done <- p }()
	select {
	case <-r.channel.ComputeWake():
	case p := <-done:
		r.t.Fatalf("agent ended before joining compute: %v", p)
	case <-ctx.Done():
		r.t.Fatal(ctx.Err())
	}
	jobs := r.takeAgentJobs(ctx)
	if jobs.Workspace != workspace || jobs.Turn != contract.TurnID(ended.ID) {
		r.t.Fatalf("attempt barrier: %+v", jobs)
	}
	agent, err := r.st.Agent(ctx, ended.ID)
	if err != nil || agent.State != store.AgentRunning {
		r.t.Fatalf("ended before compute answered: %+v %v", agent, err)
	}
	if _, p := r.s.ComputeAnswer(ctx, r.owner, contract.ComputeAnswerRequest{ID: jobs.ID, Workspace: workspace, Jobs: []contract.ShellJobID{"other"}}); p != nil {
		r.t.Fatal(p)
	}
	select {
	case p := <-done:
		if p != nil {
			r.t.Fatal(p)
		}
	case <-ctx.Done():
		r.t.Fatal(ctx.Err())
	}
	// A request that had passed its pin check before settlement cannot run now.
	if _, p := r.s.compute(ctx, r.child, contract.ComputeCall{Workspace: workspace, Turn: jobs.Turn, Tool: &contract.ToolRequest{Tool: "write"}}); p == nil || p.Code != contract.ErrStale {
		r.t.Fatalf("late compute: %v", p)
	}
}

// No real adapter runs: the engine still admits a real activation, claims its
// generation once and reattaches the same name even after an ordinary refusal.
// A lost native process must retire the name's binding before acknowledging it.
func TestAgentDispatchClaimsAndResumesOnlyItsOwnLink(t *testing.T) {
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	if err := r.st.AddAgyAccount(r.ctx, "fixture", "fixture", r.now()); err != nil {
		t.Fatal(err)
	}
	storetest.EngineObserver(t, r.st, "host")
	activation := storetest.Activate(t, r.st, contract.ProviderAgy, "fixture")
	r.exec("UPDATE sessions SET profile='gem' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "compute", "")
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binding := make(chan private.Conversation, 1)
	r.s.SetRuntime(ctx, ctx, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		binding <- c
		return fixtureStream{messages: m, lost: lost}
	})
	run := r.run(`export const meta={name:'isolate',profiles:['gem']}
return await agent('read')`).Run
	r.boxGets()
	generation := ""
	for _, key := range []string{"first", "refusal", "crash", "fresh"} {
		dir := "/tmp/" + key
		node := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Profile = "gem"
			req.Name = "reader"
			req.Grant = &contract.Workflow2AgentGrant{Cwd: dir, ReadOnly: true}
		})
		turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: key, Name: "reader", Persist: true, Post: true, Tools: contract.AgentReadOnlyTools, Dir: dir, Profile: contract.WorkflowProfile{Name: "gem"}, TimeoutMS: 5000}
		req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
		response := make(chan contract.AgentDispatchResponse, 1)
		dispatch := func(request context.Context) {
			answer, p := r.s.AgentDispatch(request, r.owner, req)
			if p != nil && request.Err() == nil {
				t.Errorf("%s: %v", key, p)
			}
			response <- answer
		}
		request, disconnect := context.WithCancel(ctx)
		defer disconnect()
		go dispatch(request)
		select {
		case <-r.channel.AgentReadyWake():
			if !r.s.relays.ready(r.child)[turn.ID] {
				t.Fatal("compute notified about the wrong agent")
			}
		case answer := <-response:
			t.Fatalf("dispatch ended before ready: %+v", answer)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case m := <-host.messages:
			hosted := m.Body.(contract.AgentTurn)
			c := <-binding
			if key == "first" || key == "fresh" {
				if c.Generation == generation {
					t.Fatalf("%s did not start a new generation: %q", key, generation)
				}
				generation = c.Generation
			}
			if generation == "" || c.Generation != generation || c.Activation != activation || c.Agent != turn.Key() || hosted.ID != turn.ID || hosted.Conversation.Generation != generation || hosted.Profile.Model != c.Model {
				t.Fatalf("wrong host binding: %+v turn %+v", c, hosted)
			}
			hello, p := r.s.RuntimeHello(ctx, c)
			if p != nil || !hello.Agent || hello.SearchWeb || hello.Workdir != dir || hello.Harness != contract.HarnessAgy {
				t.Fatalf("hello %+v %v", hello, p)
			}
		case answer := <-response:
			t.Fatalf("dispatch ended before attachment: %+v", answer)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if key == "first" {
			// Compute loses its HTTP request. Its replacement must join the
			// existing link; neither a different box nor a new prompt may join.
			disconnect()
			select {
			case answer := <-response:
				if answer.Result != nil {
					t.Fatalf("disconnect ended provider work: %+v", answer)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			changed := req
			changed.Turn.Prompt = "another prompt"
			if _, p := r.s.AgentDispatch(ctx, r.owner, changed); p == nil || p.Code != contract.ErrForbidden {
				t.Fatalf("changed dispatch joined: %v", p)
			}
			if _, p := r.s.AgentDispatch(ctx, asSession(r.lead), req); p == nil {
				t.Fatal("other session joined")
			}
			go dispatch(ctx)
			// Lose two links during the same attempt. A queued steer can
			// cross the gap; no prior prompt or steer may come back.
			for _, text := range []string{"first steer", "second steer"} {
				select {
				case host.disconnect <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: turn.ID, Text: text}); p != nil {
					t.Fatal(p)
				}
				select {
				case m := <-host.messages:
					if steer, ok := m.Body.(contract.Workflow2Steer); !ok || steer.Text != text {
						t.Fatalf("replayed or missing message: %T %+v", m.Body, m.Body)
					}
					if c := <-binding; c.Generation != generation || c.Agent != turn.Key() || c.Activation != activation {
						t.Fatalf("changed worker on reconnect: %+v", c)
					}
				case answer := <-response:
					t.Fatalf("transient disconnect ended the attempt: %+v", answer)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		}
		end := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted, Final: key}
		if key == "refusal" || key == "crash" {
			end.Outcome, end.Error, end.Final = contract.TurnFailed, key, ""
			end.Abandoned = key == "crash"
		}
		r.joinAgentCompute(ctx, end, "compute")
		if end.Abandoned {
			if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("abandoned generation still bound at ACK: %v", err)
			}
		}
		select {
		case host.disconnect <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case answer := <-response:
			if answer.Result == nil || answer.Result.ID != turn.ID || answer.Result.Final != end.Final || answer.Result.Outcome != end.Outcome || answer.Result.Abandoned != end.Abandoned {
				t.Fatalf("wrong result %+v", answer)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		// The answer made it to the engine, not necessarily to compute.
		again, p := r.s.AgentDispatch(ctx, r.owner, req)
		if p != nil || again.Result == nil || again.Result.Final != end.Final || again.Result.Outcome != end.Outcome || again.Result.Error != end.Error || again.Result.Abandoned != end.Abandoned {
			t.Fatalf("lost settled answer: %+v %v", again, p)
		}
		late := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true}
		if changed, err := r.st.EndAgent(ctx, r.child, late, r.now()); err != nil || changed {
			t.Fatalf("late abandonment replaced success: %v %v", changed, err)
		}
		if key == "fresh" {
			r.agentWorkspace(r.child, "replacement", "")
			if _, p := r.s.AgentDispatch(ctx, r.owner, req); p == nil {
				t.Fatal("replaced workspace obtained cached answer")
			}
		}
		if end.Outcome == contract.TurnFailed {
			r.nodeEnd(run, key, contract.Workflow2NodeFailed, "")
		} else {
			r.nodeEnd(run, key, contract.Workflow2NodeDone, `"ok"`)
		}
		if r.s.relays.relay(turn.ID) != nil {
			t.Fatal("delivered answer still retained")
		}
	}
	if host.links.Load() != 6 || host.resume.Load() != 4 {
		t.Fatalf("links %d resumes %d", host.links.Load(), host.resume.Load())
	}
}

// A workflow agent's attempt claims each Dyna tool invocation once, reader and writer alike, only while it runs on its ready
// compute: unlike its session's turn, never on a failed box. Its claims go when the attempt ends.
func TestAgentDirectToolClaims(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "box", "")
	activation := activateTestModel(t, r.s, crewFastModel, crewDeepModel)
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := r.run(wf2OneShot).Run
	claims := func() int {
		t.Helper()
		var n int
		if err := r.st.Read().QueryRow(`SELECT count(*) FROM runtime_tool_claims`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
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
		c := private.Conversation{Session: r.child, Room: r.room, Workspace: "box", Generation: key, Agent: turn.Key(), Activation: activation, Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}}
		binding := store.Admission{Profile: "fast", Model: c.Model, Activation: c.Activation, Revision: snapshot.Revision}
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding, contract.HarnessPig, 0); err != nil {
			t.Fatal(err)
		}
		attempt := contract.TurnID(agent)
		if claimed, err := r.st.ClaimRuntimeTool(r.ctx, c, attempt, "post_1"); err != nil || !claimed {
			t.Fatalf("%s: %v %v", key, claimed, err)
		}
		if claimed, err := r.st.ClaimRuntimeTool(r.ctx, c, attempt, "post_1"); err != nil || claimed {
			t.Fatalf("%s again: %v %v", key, claimed, err)
		}
		boxState := func(state string) {
			t.Helper()
			if err := r.st.Write(r.ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE boxes SET state=? WHERE session=?`, state, r.child)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Not without the attempt, nor for another attempt, nor from another session.
		other := c
		other.Session = r.root
		for _, tc := range []struct {
			c    private.Conversation
			turn contract.TurnID
		}{{c, ""}, {c, "agent_other"}, {other, attempt}} {
			if _, err := r.st.ClaimRuntimeTool(r.ctx, tc.c, tc.turn, "post_2"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s %s: %v", tc.c.Session, tc.turn, err)
			}
		}
		boxState("failed")
		if _, err := r.st.ClaimRuntimeTool(r.ctx, c, attempt, "post_3"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s on a failed box: %v", key, err)
		}
		boxState("ready")
		if err := r.st.SealRuntimeTools(r.ctx, r.child, attempt); err != nil {
			t.Fatal(err)
		}
		if claimed, err := r.st.ClaimRuntimeTool(r.ctx, c, attempt, "post_4"); err != nil || claimed {
			t.Fatalf("%s after its seal: %v %v", key, claimed, err)
		}
		if claims() != 2 {
			t.Fatalf("%s keeps %d claims", key, claims())
		}
		r.nodeEnd(run, key, contract.Workflow2NodeDone, `"ok"`)
		if claims() != 0 {
			t.Fatalf("%s's ended attempt keeps %d claims", key, claims())
		}
	}
}

func TestAbandonedAgentRetiresAfterComputeCancellation(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "ws", "")
	a := activateTestModel(t, r.s, crewFastModel, crewDeepModel)
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := r.run(wf2OneShot).Run
	c := private.Conversation{Session: r.child, Room: r.room, Workspace: "ws", Activation: a, Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}}
	start := func(key string) contract.AgentID {
		t.Helper()
		id := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Name = "review"
			req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/tree"}
		}).Agent
		turn := contract.AgentTurn{ID: id, Run: run, Node: key, Name: "review", Post: true, Persist: true, Tools: contract.AgentTools, Dir: "/tmp/tree", Profile: contract.WorkflowProfile{Name: "fast"}}
		admission := store.Admission{Profile: "fast", Model: c.Model, Activation: a, Revision: snapshot.Revision}
		bound, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, admission, contract.HarnessPig, 0)
		if err != nil || bound.Generation != key {
			t.Fatalf("new attempt %s: generation=%s err=%v", key, bound.Generation, err)
		}
		c.Generation, c.Agent = key, turn.Key()
		return id
	}
	first := start("first")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *contract.Error, 1)
	go func() {
		_, p := r.s.AgentEnded(ctx, r.owner, contract.AgentEndedRequest{ID: first, Abandoned: true, Outcome: contract.TurnFailed})
		done <- p
	}()
	select {
	case <-r.channel.ComputeWake():
		cancel()
	case p := <-done:
		t.Fatalf("did not wait on compute: %v", p)
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot")
	}
	if p := <-done; p != nil {
		t.Fatal(p)
	}
	if _, err := r.st.AgentConversation(r.ctx, r.child, c.Agent); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandoned binding: %v", err)
	}
	r.nodeEnd(run, "first", contract.Workflow2NodeFailed, "")
	second := start("second")
	r.nodeEnd(run, "second", contract.Workflow2NodeStopped, "")
	if _, err := r.st.AgentConversation(r.ctx, r.child, c.Agent); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("forced node ending %s kept binding: %v", second, err)
	}
	third := start("third")
	// Stop the entire run after a direct post won its claim and resolved the
	// address, but before it can commit its wake.
	invoked := false
	_, problem := r.s.RuntimeTool(r.ctx, c, contract.ToolRequest{Turn: contract.TurnID(third), Call: "post-1", Tool: "post"}, func() ([]byte, *contract.Error) {
		agent, err := r.st.Agent(r.ctx, third)
		if err != nil {
			t.Fatal(err)
		}
		via, err := r.st.WorkflowAgentVia(r.ctx, agent)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := r.st.Session(r.ctx, r.child)
		if err != nil {
			t.Fatal(err)
		}
		if stopped, err := r.st.EndWorkflow2Run(r.ctx, run, 0, contract.Workflow2Stopped, "", "stop", r.now()); err != nil || !stopped {
			t.Fatalf("stop: %t %v", stopped, err)
		}
		invoked = true
		return nil, r.s.ownerInput(r.ctx, owner, via, third, contract.PostRequest{Text: "late"})
	})
	if !invoked || problem == nil || len(r.ownerInputs()) != 0 {
		t.Fatalf("post after stop: invoked=%t problem=%v", invoked, problem)
	}
}
