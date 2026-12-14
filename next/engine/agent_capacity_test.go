package engine

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

// A full runtime refuses before reading the channel, for a parked resume as
// well as for first creation. Only the latter can give up its worker claim.
type fullAgentHost struct {
	fixtureRuntime
	full  atomic.Bool
	fresh atomic.Int32
	block chan chan struct{}
}

func (f *fullAgentHost) Serve(ctx context.Context, a private.Activation, id contract.SessionID, g string, h http.Handler) error {
	f.fresh.Add(1)
	if f.full.Load() {
		return providerhost.ErrCapacity
	}
	return f.fixtureRuntime.Serve(ctx, a, id, g, h)
}

func (f *fullAgentHost) Resume(ctx context.Context, a private.Activation, id contract.SessionID, g string, h http.Handler) error {
	if f.full.Load() {
		f.resume.Add(1)
		select {
		case gate := <-f.block:
			if gate != nil {
				gate <- struct{}{}
				<-gate
			}
		default:
		}
		return providerhost.ErrCapacity
	}
	return f.fixtureRuntime.Resume(ctx, a, id, g, h)
}

func TestAgentCapacityKeepsTheParkedNameAndQueuedInput(t *testing.T) {
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	r.exec("UPDATE sessions SET profile='other' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "compute", "")
	activateTestModel(t, r.s)
	if _, err := r.s.providerGate.catalog(r.ctx); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := &fullAgentHost{block: make(chan chan struct{}, 2), fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}}
	r.s.SetRuntime(ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	run := r.run(`export const meta={name:'capacity',profiles:['other']}`).Run
	r.boxGets()
	var generation string
	for _, key := range []string{"first", "stop", "timeout", "lost-request", "slow-jobs", "fast-jobs", "resume"} {
		host.full.Store(true)
		node := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Profile, req.Name = "other", "reader"
			req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/test", ReadOnly: true}
		})
		turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: key, Name: "reader", Persist: true, Prompt: key, Post: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "other"}}
		if key == "timeout" {
			turn.TimeoutMS = 50
		}
		req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
		results := make(chan *contract.AgentEndedRequest, 1)
		dispatch := func(request context.Context) {
			answer, problem := r.s.AgentDispatch(request, r.owner, req)
			if problem != nil && request.Err() == nil {
				t.Error(problem)
			}
			results <- answer.Result
		}
		request, disconnect := context.WithCancel(ctx)
		defer disconnect()
		var gate chan struct{}
		if key == "slow-jobs" || key == "fast-jobs" {
			gate = make(chan struct{})
			if key == "fast-jobs" {
				host.block <- nil // hold the second try instead of the first
			}
			host.block <- gate
		}
		go dispatch(request)
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		} else if key != "timeout" {
			waitFor(t, func() bool {
				r.s.relays.mu.Lock()
				defer r.s.relays.mu.Unlock()
				relay := r.s.relays.remote[turn.ID]
				return relay != nil && relay.refused
			})
		}
		want, state := contract.TurnCompleted, contract.Workflow2NodeDone
		switch key {
		case "first", "resume":
			if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: turn.ID, Text: "more"}); p != nil {
				t.Fatal(p)
			}
			host.full.Store(false)
			select {
			case got := <-host.messages:
				if m := got.Body.(contract.AgentTurn); m.ID != node.Agent || m.Prompt != key {
					t.Fatalf("wrong start: %+v", m)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if steer := (<-host.messages).Body.(contract.Workflow2Steer); steer.Text != "more" {
				t.Fatalf("wrong steer: %+v", steer)
			}
			r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: want}, "compute")
			host.disconnect <- struct{}{}
		case "stop":
			// The HTTP waiter is gone; stop must interrupt the admission itself.
			disconnect()
			if got := <-results; got != nil {
				t.Fatalf("lost request ended the attempt: %+v", got)
			}
			if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: turn.ID, Stop: true}); p != nil {
				t.Fatal(p)
			}
			go dispatch(ctx)
			want, state = contract.TurnStopped, contract.Workflow2NodeStopped
		case "lost-request":
			// Compute gave up before receiving ready. No snapshot is needed
			// for a prompt that has only received explicit refusals.
			want, state = contract.TurnStopped, contract.Workflow2NodeStopped
			if _, p := r.s.AgentEnded(ctx, r.owner, contract.AgentEndedRequest{ID: turn.ID, Outcome: want, Abandoned: true}); p != nil {
				t.Fatal(p)
			}
		case "slow-jobs", "fast-jobs":
			// Compute cancels before seeing ready while a strict Resume is
			// still outstanding. Its jobs ACK can race the refusal either way.
			want, state = contract.TurnStopped, contract.Workflow2NodeStopped
			ended := make(chan *contract.Error, 1)
			go func() {
				_, p := r.s.AgentEnded(ctx, r.owner, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Abandoned: true})
				ended <- p
			}()
			select {
			case <-r.channel.ComputeWake():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			jobs := r.s.takeCompute(r.child, r.channel)[0]
			if !jobs.Jobs || jobs.Turn != contract.TurnID(turn.ID) || r.s.relays.ready(r.child)[turn.ID] {
				t.Fatal("waiting for jobs without stopping admission first")
			}
			if key == "slow-jobs" {
				close(gate)
				select {
				case <-r.s.relays.relay(turn.ID).done: // a refusal needs no jobs snapshot
				case <-time.After(2 * time.Second):
					t.Fatal("capacity refusal retried or waited for jobs after stop")
				}
			}
			if _, p := r.s.ComputeAnswer(ctx, r.owner, contract.ComputeAnswerRequest{ID: jobs.ID, Workspace: jobs.Workspace}); p != nil {
				t.Fatal(p)
			}
			if key == "fast-jobs" {
				close(gate)
			}
			if p := <-ended; p != nil {
				t.Fatal(p)
			}
		case "timeout":
			want, state = contract.TurnFailed, contract.Workflow2NodeFailed
		}
		select {
		case got := <-results:
			if got == nil || got.ID != turn.ID || got.Outcome != want || got.Abandoned {
				t.Fatalf("%s: %+v", key, got)
			}
		case <-ctx.Done():
			t.Fatalf("%s: %v", key, ctx.Err())
		}
		r.nodeEnd(run, key, state, "")
		current, err := r.st.AgentConversation(ctx, r.child, turn.Key())
		if key == "first" {
			generation = current.Generation
		}
		if err != nil || generation == "" || current.Generation != generation || r.s.computePending(r.child) != 0 {
			t.Fatalf("%s lost the parked name or waited for compute: %+v %v", key, current, err)
		}
	}
	if host.fresh.Load() != 2 || host.resume.Load() != 8 || host.links.Load() != 2 {
		t.Fatalf("fresh %d resumes %d starts %d", host.fresh.Load(), host.resume.Load(), host.links.Load())
	}
}

func TestAgentCapacityBoundAndAmbiguousDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(Service)
		ctx := t.Context()
		relay, _, _ := s.relays.join(ctx, "owner", "waiting", [32]byte{}, false)
		relay.ready = true
		calls := 0
		target := runtimeTarget{serve: func(context.Context, <-chan contract.BoxMessage) error {
			calls++
			return providerhost.ErrCapacity
		}}
		start := time.Now()
		result := s.serveAgentLink(ctx, ctx, relay, target, 0)
		if result == nil || result.Abandoned || result.Outcome != contract.TurnFailed || time.Since(start) != 5*time.Minute || calls < 2 || calls > 35 {
			t.Fatalf("after %v and %d calls: %+v", time.Since(start), calls, result)
		}
		relay, _, _ = s.relays.join(ctx, "owner", "lost", [32]byte{}, false)
		relay.ready = true
		relay.messages <- contract.BoxMessage{Body: contract.AgentTurn{ID: relay.id}}
		calls = 0
		target.serve = func(_ context.Context, messages <-chan contract.BoxMessage) error {
			calls++
			if calls == 1 {
				<-messages
				return providerhost.ErrDisconnected
			}
			return providerhost.ErrCapacity
		}
		if got := s.serveAgentLink(ctx, ctx, relay, target, 0); got != nil || calls != 2 || len(relay.messages) != 0 || relay.refused {
			t.Fatalf("claimed an unknown start never ran: %+v after %d calls", got, calls)
		}
	})
}
