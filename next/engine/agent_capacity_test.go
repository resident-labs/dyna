package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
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

func capacityRig(t *testing.T, harness contract.Harness) (*wf2Rig, contract.WorkflowRunID) {
	t.Helper()
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	r.exec("UPDATE sessions SET profile='other' WHERE id=?", r.child)
	r.agentWorkspace(r.child, "compute", harness)
	if harness == "" {
		activateTestModel(t, r.s)
		if _, err := r.s.providerGate.catalog(r.ctx); err != nil {
			t.Fatal(err)
		}
	}
	run := r.run(`export const meta={name:'capacity',profiles:['other']}`).Run
	r.boxGets()
	return r, run
}

func capacityTurn(r *wf2Rig, run contract.WorkflowRunID, key string) contract.AgentTurn {
	node := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Profile, req.Name = "other", "reader"
		req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/test", ReadOnly: true}
	})
	return contract.AgentTurn{ID: node.Agent, Run: run, Node: key, Name: "reader", Persist: true, Prompt: key, Post: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "other"}}
}

func TestAgentCapacityKeepsTheParkedNameAndQueuedInput(t *testing.T) {
	r, run := capacityRig(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := &fullAgentHost{block: make(chan chan struct{}, 2), fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}}
	r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	var generation string
	for _, key := range []string{"first", "stop", "timeout", "lost-request", "slow-jobs", "fast-jobs", "resume"} {
		host.full.Store(true)
		turn := capacityTurn(r, run, key)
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
		before := host.resume.Load() + host.fresh.Load()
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
				return relay != nil && relay.ready && !relay.launched && host.resume.Load()+host.fresh.Load() > before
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
				if m := got.Body.(contract.AgentTurn); m.ID != turn.ID || m.Prompt != key {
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
			jobs := r.takeAgentJobs(ctx)
			if jobs.Turn != contract.TurnID(turn.ID) || r.s.relays.ready(r.child)[turn.ID] {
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

func TestAgentCapacityStopBetweenBindingAndReady(t *testing.T) {
	for _, placement := range []string{"provider", "local"} {
		t.Run(placement, func(t *testing.T) {
			var harness contract.Harness
			if placement == "local" {
				harness = contract.HarnessPig
			}
			r, run := capacityRig(t, harness)
			turn := capacityTurn(r, run, "task")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			session, err := r.st.Session(ctx, r.child)
			if err != nil {
				t.Fatal(err)
			}
			relay, _, _ := r.s.relays.join(ctx, ctx, r.child, turn.ID, store.AgentAttempt{})
			bound, problem := r.s.bindAgent(relay, session, contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}, "generation")
			if problem != nil {
				t.Fatal(problem)
			}
			// Pause after the binding write. Resume dispatch while the stop
			// has been recorded but before it can commit a terminal answer.
			relay.endMu.Lock()
			ended := make(chan *contract.Error, 1)
			go func() {
				_, p := r.s.AgentEnded(ctx, r.owner, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Abandoned: true})
				ended <- p
			}()
			select {
			case <-relay.retries.Done():
			case <-ctx.Done():
				relay.endMu.Unlock()
				t.Fatal(ctx.Err())
			}
			if placement == "provider" {
				turn.Conversation = &bound.ConversationStart
				go func() {
					result := r.s.runRemoteAgent(relay, r.owner, turn, runtimeTarget{serve: func(context.Context, <-chan contract.BoxMessage, *runtimeAdmission) error {
						t.Error("launched after cancellation")
						return providerhost.ErrCapacity
					}})
					r.s.relays.finish(relay, contract.AgentDispatchResponse{Result: &result}, nil)
				}()
				// Let dispatch finish its launch decision before settlement.
				select {
				case <-relay.gone:
				case <-ctx.Done():
					relay.endMu.Unlock()
					t.Fatal(ctx.Err())
				}
			}
			relay.endMu.Unlock()
			if p := <-ended; p != nil {
				t.Fatal(p)
			}
			if placement == "provider" {
				<-relay.done
				if got := relay.answer.Result; got.Abandoned || got.Outcome != contract.TurnStopped || r.s.computePending(r.child) != 0 {
					t.Fatalf("lost registered stop: %+v", got)
				}
			} else {
				r.s.relays.finish(relay, contract.AgentDispatchResponse{}, nil)
			}
			r.nodeEnd(run, "task", contract.Workflow2NodeStopped, "")
			current, err := r.st.AgentConversation(ctx, r.child, turn.Key())
			if placement == "provider" {
				if err != nil || current.Generation != bound.Generation {
					t.Fatalf("lost provider binding: %+v %v", current, err)
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("kept abandoned local binding: %+v %v", current, err)
			}
		})
	}
}

// Only a start that keeps failing gives up after a while. An agent in line for a full provider stays there for as long as its
// own timeout allows.
func TestAgentWaitsInLineLongerThanForAFailingStart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		full, failing time.Duration // the provider has no room, then no answer, and then takes the agent
		timeout       time.Duration
		from, to      time.Duration // when it starts, or fails
		fails         bool
	}{
		{name: "full", full: 3 * time.Hour, timeout: 5 * time.Hour, from: 3 * time.Hour, to: 3*time.Hour + 15*time.Second},
		{name: "full without a timeout", full: 24 * time.Hour, from: 24 * time.Hour, to: 24*time.Hour + 15*time.Second},
		{name: "full past the timeout", full: 3 * time.Hour, timeout: time.Hour, from: time.Hour, to: time.Hour, fails: true},
		{name: "failing", failing: 10 * time.Minute, timeout: time.Hour, from: 5 * time.Minute, to: 5 * time.Minute, fails: true},
		{name: "failing briefly", full: time.Hour, failing: 2 * time.Minute, from: time.Hour + 2*time.Minute, to: time.Hour + 3*time.Minute},
		{name: "failing after a wait", full: time.Hour, failing: time.Hour, from: time.Hour + 5*time.Minute, to: time.Hour + 5*time.Minute + 15*time.Second, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := new(Service)
				relay, _, _ := s.relays.join(t.Context(), t.Context(), "owner", "waiting", store.AgentAttempt{})
				defer relay.cancel()
				relay.ready = true
				start := time.Now()
				result := s.serveAgentLink(t.Context(), relay, runtimeTarget{serve: func(context.Context, <-chan contract.BoxMessage, *runtimeAdmission) error {
					switch waited := time.Since(start); {
					case waited < tc.full:
						return providerhost.ErrCapacity
					case waited < tc.full+tc.failing:
						return providerhost.ErrLinkNotStarted
					}
					return nil
				}}, tc.timeout)
				if took := time.Since(start); took < tc.from || took > tc.to {
					t.Errorf("ended after %v", took)
				}
				if relay.launched == tc.fails || (result != nil) != tc.fails || result != nil && (result.Outcome != contract.TurnFailed || result.Abandoned) {
					t.Errorf("launched %t: %+v", relay.launched, result)
				}
			})
		})
	}
}

func TestAgentCapacityAfterAnAmbiguousDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(Service)
		ctx := t.Context()
		relay, _, _ := s.relays.join(ctx, ctx, "owner", "lost", store.AgentAttempt{})
		relay.ready = true
		relay.messages <- contract.BoxMessage{Body: contract.AgentTurn{ID: relay.id}}
		calls := 0
		target := runtimeTarget{serve: func(_ context.Context, messages <-chan contract.BoxMessage, _ *runtimeAdmission) error {
			calls++
			if calls == 1 {
				<-messages
				return providerhost.ErrDisconnected
			}
			return providerhost.ErrCapacity
		}}
		if got := s.serveAgentLink(ctx, relay, target, 0); got != nil || calls != 2 || len(relay.messages) != 0 || !relay.launched {
			t.Fatalf("claimed an unknown start never ran: %+v after %d calls", got, calls)
		}
	})
}

func TestAgentAfterShutdownDuringDrain(t *testing.T) {
	r, run := capacityRig(t, "")
	turn := capacityTurn(r, run, "queued")
	req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lifetime, shutdown := context.WithCancel(ctx)
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage)}
	r.s.SetRuntime(lifetime, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	shutdown()
	r.st.DrainDispatch()
	done := make(chan *contract.Error, 1)
	go func() { _, p := r.s.AgentDispatch(ctx, r.owner, req); done <- p }()
	select {
	case msg := <-host.messages:
		t.Fatalf("dispatched %T after shutdown during drain", msg.Body)
	case p := <-done:
		if p == nil {
			t.Fatal("accepted fresh agent during shutdown")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestAgentShutdownStopsCapacityRetriesNotActiveLinks(t *testing.T) {
	s := new(Service)
	links := t.Context()
	admission, shutdown := context.WithCancel(links)
	defer shutdown()
	relay, _, _ := s.relays.join(admission, links, "owner", "queued", store.AgentAttempt{})
	defer relay.cancel()
	relay.ready = true
	calls := 0
	target := runtimeTarget{serve: func(link context.Context, _ <-chan contract.BoxMessage, _ *runtimeAdmission) error {
		calls++
		shutdown()
		if link.Err() != nil {
			t.Fatal("shutdown disconnected a live link")
		}
		if calls > 1 {
			t.Fatal("launched after shutdown")
		}
		return providerhost.ErrCapacity
	}}
	result := s.serveAgentLink(relay.ctx, relay, target, 0)
	if calls != 1 || result == nil || result.Outcome != contract.TurnStopped || result.Abandoned {
		t.Fatalf("calls=%d result=%+v", calls, result)
	}
}

type preflightStopHost struct {
	fixtureRuntime
	first func()
}

func (h *preflightStopHost) Serve(ctx context.Context, a private.Activation, id contract.SessionID, g string, handler http.Handler) error {
	if h.first != nil {
		h.first()
		h.first = nil
		return providerhost.ErrLinkNotStarted
	}
	return h.fixtureRuntime.Serve(ctx, a, id, g, handler)
}

func TestStopDuringAgentLookup(t *testing.T) {
	r, run := capacityRig(t, "")
	turn := capacityTurn(r, run, "queued")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host := &preflightStopHost{fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage)}}
	host.first = func() {
		if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: turn.ID, Stop: true}); p != nil {
			t.Error(p)
		}
	}
	r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	done := make(chan contract.AgentDispatchResponse, 1)
	go func() {
		out, p := r.s.AgentDispatch(ctx, r.owner, contract.AgentDispatchRequest{Turn: turn, Workspace: "compute"})
		if p != nil && ctx.Err() == nil {
			t.Error(p)
		}
		done <- out
	}()
	select {
	case out := <-done:
		if out.Result == nil || out.Result.Outcome != contract.TurnStopped {
			t.Fatalf("want stopped: %+v", out)
		}
	case msg := <-host.messages:
		t.Fatalf("accepted Stop during known unopened claim, but fresh worker still received %T", msg.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestAgentPreflightRetryBoundary(t *testing.T) {
	for _, phase := range []string{"deadline", "ambiguous", "lost"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := new(Service)
				ctx := t.Context()
				relay, _, _ := s.relays.join(ctx, ctx, "owner", "agent", store.AgentAttempt{})
				defer relay.cancel()
				relay.ready = true
				calls := 0
				target := runtimeTarget{serve: func(context.Context, <-chan contract.BoxMessage, *runtimeAdmission) error {
					calls++
					if calls > 3 {
						t.Fatal("retried terminal loss")
					}
					switch phase {
					case "ambiguous":
						if calls == 1 {
							return providerhost.ErrDisconnected
						}
						if calls == 2 {
							return providerhost.ErrLinkNotStarted
						}
						return providerhost.ErrCapacity
					case "lost":
						return fmt.Errorf("%w: %w", providerhost.ErrLinkNotStarted, providerhost.ErrRuntimeLost)
					default:
						if calls > 1 {
							t.Fatal("new admission after the deadline")
						}
						return providerhost.ErrLinkNotStarted
					}
				}}
				out := s.serveAgentLink(ctx, relay, target, time.Millisecond)
				switch phase {
				case "deadline":
					if out == nil || out.Outcome != contract.TurnFailed || out.Abandoned || relay.launched || calls != 1 {
						t.Fatalf("timeout: %+v, calls=%d", out, calls)
					}
				case "ambiguous":
					if out != nil || !relay.launched || calls != 3 {
						t.Fatalf("strict reconnect became a fresh launch: %+v calls=%d", out, calls)
					}
				case "lost":
					if out != nil || calls != 1 {
						t.Fatalf("runtime loss did not end reconnect: %+v, calls=%d", out, calls)
					}
				}
			})
		})
	}
}
