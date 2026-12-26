package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/agent"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/model"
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
	r.s.SetGitHubTools(http.NotFoundHandler())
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
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding, contract.HarnessPig, 0, r.now()); err != nil {
			t.Fatal(err)
		}
		hello, p := r.s.RuntimeHello(r.ctx, c)
		if p != nil || !hello.Agent || hello.Generation != key || hello.Root || hello.Workdir != turn.Dir || hello.Model.ID != "m" {
			t.Fatalf("hello %+v %v", hello, p)
		}
		if hello.GitHub != readOnly {
			t.Fatalf("read-only GitHub grant=%t, expected %t", hello.GitHub, readOnly)
		}
		pin := private.Pin{Turn: contract.TurnID(agent)}
		if p := r.s.CheckConversation(r.ctx, c, pin); p != nil {
			t.Fatal(p)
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
		target := runtimeTarget{serve: func(ctx context.Context, in <-chan contract.BoxMessage, _ *runtimeAdmission) error {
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
		relay, _, _ := r.s.relays.join(ctx, ctx, r.child, turn.ID, store.AgentAttempt{})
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

const agyAgentScript = `export const meta={name:'isolate',profiles:['gem']}
return await agent('read')`

func agyAgentRig(t *testing.T) (*wf2Rig, private.Activation, contract.AgentTurn) {
	t.Helper()
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: agyAgentScript}); p == nil {
		t.Fatal("an agy host enabled a workflow")
	}
	if err := r.st.AddAgyAccount(r.ctx, "test-account", "fixture", r.now()); err != nil {
		t.Fatal(err)
	}
	activation := storetest.Activate(t, r.st, contract.ProviderAgy, "test-account")
	r.exec("UPDATE sessions SET profile='gem' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "ws", "")
	run := r.run(agyAgentScript).Run
	started := r.nodeStart(run, "test", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Profile = "gem"
		req.Name = "agent"
		req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/tree", ReadOnly: true}
	})
	turn := contract.AgentTurn{ID: started.Agent, Run: run, Node: "test", Profile: contract.WorkflowProfile{Name: "gem"}, Post: true, Name: "agent", Persist: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/tree"}
	return r, activation, turn
}

func TestAgyRolesRequireAnActiveRuntimeAndComputeOnlyWorkspace(t *testing.T) {
	r, activation, turn := agyAgentRig(t)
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
	storetest.Hold(t, r.st, activation)
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: agyAgentScript}); p == nil {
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
	r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true, ModelRetryAfterSeconds: 3600}, "ws")
	if limits, err := r.st.ACPLimits(ctx, r.now()); err != nil || len(limits) != 0 {
		t.Fatal("compute reported a provider limit", limits, err)
	}
	if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandoned agent binding: %v", err)
	}
	if got, p := r.s.AgentDispatch(ctx, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}); p != nil || got.Result == nil || !got.Result.Abandoned || got.Result.ModelRetryAfterSeconds != 0 {
		t.Fatalf("settled attempt without relay or binding: %+v %v", got.Result, p)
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
	activation := storetest.Activate(t, r.st, contract.ProviderAgy, "fixture")
	r.exec("UPDATE sessions SET profile='gem' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "compute", "")
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binding := make(chan private.Conversation, 1)
	stream := func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		binding <- c
		return fixtureStream{messages: m, lost: lost}
	}
	r.s.SetRuntime(ctx, ctx, host, stream)
	run := r.run(`export const meta={name:'isolate',profiles:['gem']}
return await agent('read')`).Run
	r.boxGets()
	generation := ""
	for _, key := range []string{"first", "slot", "refusal", "crash", "fresh"} {
		dir := "/tmp/" + key
		node := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Profile = "gem"
			req.Name = "reader"
			req.Grant = &contract.Workflow2AgentGrant{Cwd: dir, ReadOnly: true}
		})
		turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: key, Name: "reader", Persist: true, Post: true, Tools: contract.AgentReadOnlyTools, Dir: dir, Profile: contract.WorkflowProfile{Name: "gem"}, TimeoutMS: 5000}
		req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
		if key == "first" || key == "refusal" {
			// Neither a new name nor a persisted worker bypasses readiness.
			// Restart clears the live registry before any worker GET arrives.
			restarted := New(r.st, fakeBoxes{}, profiles, r.s.now)
			handle, _ := restarted.live.CreateSession(r.child)
			handle.Lock()
			handle.SetChannel(live.NewChannel(func() {}))
			handle.Unlock()
			r.channel.SetComputeCoreReady(false)
			for _, service := range []*Service{r.s, restarted} {
				waiting, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
				_, p := service.AgentDispatch(waiting, r.owner, req)
				if p == nil || waiting.Err() == nil || service.relays.relay(turn.ID) != nil {
					t.Fatalf("%s: attempted dispatch or allocated a relay before GET: %v", key, p)
				}
				cancel()
			}
			if attempt, err := r.st.AgentAttempt(ctx, r.child, req); err != nil || attempt.Dispatched {
				t.Fatalf("attempt committed: %t, %v", attempt.Dispatched, err)
			}
			r.channel.SetComputeCoreReady(true)
		}
		// The first box is from before exec for workflow agents.
		r.channel.SetCodemode(contract.CodemodeSupport{Session: true, Agents: key != "first"})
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
		if key == "slot" {
			// The actual workflow caller acquires its only slot before the
			// first compute GET on a fresh service. No retry by hand.
			r.s = New(r.st, fakeBoxes{}, profiles, r.s.now)
			r.s.SetRuntime(ctx, ctx, host, stream)
			session, err := r.st.Session(ctx, r.child)
			if err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "slot-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			sockets := api.NewSockets(api.New(newBoxService(r.s), nil), dir, uint32(os.Getuid()), nil)
			defer sockets.Close()
			if err := sockets.AddBox(session.Box, r.child, r.room); err != nil {
				t.Fatal(err)
			}
			client := agent.NewClient(filepath.Join(dir, "boxes", string(session.Box)+".sock"))
			go client.Run(ctx)
			agents := agent.NewAgents(ctx, agent.AgentsConfig{Workspace: "compute", Engine: client, Slots: 1})
			slot := make(chan struct{})
			go func() {
				result := agents.Do(request, turn, func() string { close(slot); return "" })
				response <- contract.AgentDispatchResponse{Result: &result}
			}()
			select {
			case <-slot:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case answer := <-response:
				t.Fatalf("slot grant failed before GET: %+v", answer.Result)
			case <-binding:
				t.Fatal("worker connected while unready")
			case <-time.After(100 * time.Millisecond):
			}
			if attempt, err := r.st.AgentAttempt(ctx, r.child, req); err != nil || attempt.Dispatched {
				t.Fatalf("slot attempt committed while unready: %v %v", attempt.Dispatched, err)
			}
			r.channel = live.NewChannel(func() {})
			r.channel.SetComputeCoreReady(true)
			handle, _ := r.s.live.CreateSession(r.child)
			handle.Lock()
			handle.SetChannel(r.channel)
			handle.Unlock()
		} else {
			go dispatch(request)
		}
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
			if key == "first" && hosted.Profile.Codemode || key == "fresh" && !hosted.Profile.Codemode {
				t.Fatalf("%s: codemode %v", key, hosted.Profile.Codemode)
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
			r.channel.SetComputeCoreReady(false)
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
		r.channel.SetComputeCoreReady(true)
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
	if host.links.Load() != 7 || host.resume.Load() != 5 {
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
		if _, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, binding, contract.HarnessPig, 0, r.now()); err != nil {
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
		bound, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: c.Workspace, Turn: turn}, key, admission, contract.HarnessPig, 0, r.now())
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

func TestDrainRefusesQueuedAgentBeforeLaunch(t *testing.T) {
	r, _, turn := agyAgentRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	admission, stop := context.WithCancel(ctx)
	defer stop()
	d := model.NewDrain()
	finish := d.Worker().Call() // another worker is still draining
	defer finish()
	server := api.New(newBoxService(r.s), nil)
	server.SetConversations(r.s)
	server.SetConversationDrain(d)
	host := &fixtureRuntime{}
	r.s.SetRuntime(admission, ctx, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		// The binding and fresh worker claim are committed, but no host
		// accepted this launch. The next engine can still start it.
		h := server.Conversation(c, m, lost)
		stop()
		d.Begin()
		return h
	})
	result, p := r.s.AgentDispatch(ctx, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn})
	if p == nil || result.Result != nil || host.links.Load() != 0 {
		t.Fatalf("result=%+v problem=%v launches=%d", result.Result, p, host.links.Load())
	}
	if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); err != nil {
		t.Fatal(err)
	}
	if a, err := r.st.Agent(ctx, turn.ID); err != nil || a.State != store.AgentRunning {
		t.Fatalf("interrupted dispatch settled: %+v %v", a, err)
	}
	if n := rows(t, r.st, "SELECT count(*) FROM runtime_workers WHERE session=?", r.child); n != 0 {
		t.Fatalf("leaked %d fresh claims", n)
	}
}

func TestDrainAdmitsAgentBeforeDelayedChannelGET(t *testing.T) {
	r, _, turn := agyAgentRig(t)
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	bound, p := r.s.admitAgent(r.ctx, session, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}, "gen")
	if p != nil {
		t.Fatal(p)
	}
	turn.Conversation = &bound.ConversationStart
	msgs := make(chan contract.BoxMessage, 2)
	msgs <- contract.BoxMessage{Body: turn}
	msgs <- contract.BoxMessage{Body: contract.AgentStop{ID: turn.ID}}
	close(msgs)
	d := model.NewDrain()
	server := api.New(newBoxService(r.s), nil)
	server.SetConversations(r.s)
	server.SetConversationDrain(d)
	host := &drainingResumeHost{}
	r.s.SetRuntime(r.ctx, r.ctx, host, server.Conversation)
	target := r.s.runtimeTarget(session, turn.Key(), bound)
	// Exercise a parked worker. Its generation alone does not prove that
	// this new agent attempt ever received its AgentTurn.
	if _, err := r.st.ClaimWorker(r.ctx, target.binding, bound.Turn); err != nil {
		t.Fatal(err)
	}
	host.resumeHandler = func(h http.Handler) {
		done := d.Begin()
		select {
		case <-done:
			t.Fatal("no launch hold before the delayed GET")
		default:
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/box/channel", nil))
		decoder := json.NewDecoder(w.Body)
		var first, second contract.BoxMessage
		if decoder.Decode(&first) != nil || first.Body.(contract.AgentTurn).ID != turn.ID || decoder.Decode(&second) != nil || second.Body.(contract.AgentStop).ID != turn.ID {
			t.Fatalf("missing start or stop: %+v %+v", first, second)
		}
		raw, _ := json.Marshal(contract.AgentStartedRequest{ID: turn.ID, Transcript: "agent.jsonl"})
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/agent.started", bytes.NewReader(raw)))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		select {
		case <-done:
			t.Fatal("released before agent.started EOF")
		default:
		}
	}
	if err := target.serve(r.ctx, msgs, new(runtimeAdmission)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.Begin():
	default:
		t.Fatal("leaked launch on lost link")
	}
	claim, err := r.st.ClaimWorker(r.ctx, target.binding, bound.Turn)
	if err != nil || !claim.AgentStarted {
		t.Fatalf("reconnect lost agent.started: %+v %v", claim, err)
	}
}
