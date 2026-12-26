package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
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

// Reattach is the live-only form of Resume. A dead worker may retain its
// HOME, but a new process cannot finish the old process's prompt.
type restartAgentHost struct {
	fullAgentHost
	live atomic.Int32
}

func (h *restartAgentHost) Reattach(ctx context.Context, a private.Activation, id contract.SessionID, g string, handler http.Handler) error {
	h.live.Add(1)
	return h.fixtureRuntime.Serve(ctx, a, id, g, handler)
}

// Keep the compute client and durable store, replace both the socket server and
// the engine. The same POST must wait through shutdown and reach strict Resume.
// An agent that started keeps the exec it opened with. One that didn't is sent its turn again, before the box has said
// that it can run exec, and gets bash.
func TestAgentDispatchSurvivesEngineRestart(t *testing.T) {
	t.Run("started", func(t *testing.T) { restartEngineUnderAgent(t, true) })
	t.Run("pending", func(t *testing.T) { restartEngineUnderAgent(t, false) })
}

func restartEngineUnderAgent(t *testing.T, started bool) {
	r, run := capacityRig(t, "")
	r.channel.SetCodemode(contract.CodemodeSupport{Session: true, Agents: true})
	node := r.nodeStart(run, "running", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Profile, req.Name = "other", "writer"
		req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/test"}
	})
	turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: "running", Name: "writer", Persist: true, Prompt: "running", Post: true, Tools: contract.AgentTools, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "other"}}
	req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "agent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	session, err := r.st.Session(ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	host := &restartAgentHost{}
	host.messages, host.disconnect = make(chan contract.BoxMessage), make(chan struct{})
	bindings := make(chan private.Conversation, 2)
	connect := func(lifetime, links context.Context) *api.Sockets {
		t.Helper()
		r.s.SetRuntime(lifetime, links, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
			bindings <- c
			return fixtureStream{messages: m, lost: lost}
		})
		server := api.New(newBoxService(r.s), nil)
		server.Stopping = lifetime.Done()
		sockets := api.NewSockets(server, dir, uint32(os.Getuid()), nil)
		if err := sockets.AddBox(session.Box, r.child, r.room); err != nil {
			t.Fatal(err)
		}
		return sockets
	}
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	links, disconnect := context.WithCancel(ctx)
	defer disconnect()
	sockets := connect(lifetime, links)
	defer sockets.Close()
	client := agent.NewClient(filepath.Join(dir, "boxes", string(session.Box)+".sock"))
	answer := make(chan *contract.AgentEndedRequest, 1)
	go func() {
		got, err := client.AgentDispatch(ctx, req)
		if err != nil && ctx.Err() == nil {
			t.Error(err)
		}
		answer <- got.Result
	}()
	select {
	case m := <-host.messages:
		if got := m.Body.(contract.AgentTurn); !got.Exec() || got.ID != turn.ID || got.Prompt != turn.Prompt {
			t.Fatalf("wrong turn: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	binding := <-bindings
	start := func() {
		t.Helper()
		if _, p := r.s.AgentStarted(ctx, r.owner, contract.AgentStartedRequest{ID: turn.ID, Transcript: "native.jsonl"}); p != nil {
			t.Fatal(p)
		}
	}
	if started {
		start()
	}
	relay := r.s.relays.relay(turn.ID)
	stop()
	disconnect()
	select {
	case <-relay.done:
	case <-ctx.Done():
		t.Fatal("engine tried to join compute on shutdown")
	}
	if a, err := r.st.Agent(ctx, turn.ID); err != nil || a.State != store.AgentRunning || (a.Transcript != "") != started {
		t.Fatalf("abandoned on shutdown: %+v %v", a, err)
	}
	if err := sockets.Close(); err != nil {
		t.Fatal(err)
	}
	r.s = New(r.st, fakeBoxes{}, r.s.profiles, r.s.now)
	r.channel = live.NewChannel(func() {})
	h, _ := r.s.live.CreateSession(r.child)
	h.Lock()
	h.SetChannel(r.channel)
	h.Unlock()
	other := req
	other.Turn.Prompt = "substituted"
	if _, p := r.s.AgentDispatch(ctx, r.owner, other); p == nil || p.Code != contract.ErrForbidden {
		t.Fatalf("new prompt joined after restart: %v", p)
	}
	next := connect(ctx, ctx)
	defer next.Close()
	select {
	case got := <-bindings:
		if got != binding {
			t.Fatalf("rebound worker: %+v -> %+v", binding, got)
		}
	case got := <-answer:
		t.Fatalf("dispatch ended during restart: %+v", got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-r.channel.AgentReadyWake():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resumes, reattaches := int32(0), int32(1)
	if !started {
		resumes, reattaches = 1, 0
		select {
		case m := <-host.messages:
			if got := m.Body.(contract.AgentTurn); got.Exec() || got.ID != turn.ID || got.Prompt != turn.Prompt {
				t.Fatalf("wrong turn after the restart: %+v", got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		start()
	}
	r.channel.SetComputeCoreReady(true)
	for _, control := range []contract.AgentControlRequest{{ID: turn.ID, Text: "new input"}, {ID: turn.ID, Stop: true}} {
		if _, p := r.s.AgentControl(ctx, r.owner, control); p != nil {
			t.Fatal(p)
		}
		select {
		case msg := <-host.messages:
			var want contract.BoxMessageBody = contract.Workflow2Steer{Text: control.Text}
			if control.Stop {
				want = contract.AgentStop{ID: turn.ID}
			}
			if msg.Body != want {
				t.Fatalf("replayed prompt or lost control: %+v", msg)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	ended := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Final: "partial", Result: json.RawMessage(`{"count":42}`), ToolCalls: 3}
	r.joinAgentCompute(ctx, ended, "compute")
	select {
	case host.disconnect <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := <-answer; !reflect.DeepEqual(got, &ended) || host.fresh.Load() != 1 || host.resume.Load() != resumes || host.live.Load() != reattaches {
		t.Fatalf("answer %+v, starts=%d resumes=%d live-only=%d", got, host.fresh.Load(), host.resume.Load(), host.live.Load())
	}
}

func TestAgentRestartRecovery(t *testing.T) {
	for _, phase := range []string{"bound", "claimed", "claimed-stop", "lost", "dead-after-start", "held", "settled", "legacy", "legacy-running"} {
		t.Run(phase, func(t *testing.T) {
			r, activation, turn := agyAgentRig(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req := contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}
			session, err := r.st.Session(ctx, r.child)
			if err != nil {
				t.Fatal(err)
			}
			bound, p := r.s.admitAgent(ctx, session, req, "original")
			if p != nil {
				t.Fatal(p)
			}
			host := &fullAgentHost{fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{}), resumeError: make(chan error, 1)}}
			if phase != "bound" {
				if _, err := r.st.ClaimWorker(ctx, r.s.runtimeTarget(session, turn.Key(), bound).binding, bound.Turn); err != nil {
					t.Fatal(err)
				}
			}
			r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return fixtureStream{messages: m, lost: lost}
			})
			ended := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted, Final: "done", Result: json.RawMessage(`{"verdict":"yes"}`), Fresh: true, ToolCalls: 2}
			switch phase {
			case "held", "legacy":
				if phase == "held" {
					storetest.Hold(t, r.st, activation)
				} else {
					r.exec(`UPDATE agents SET state='completed',dispatch_digest=NULL WHERE id=?`, turn.ID)
				}
				if _, p := r.s.AgentDispatch(ctx, r.owner, req); p == nil || p.Code != contract.ErrConflict || host.resume.Load() != 0 || host.fresh.Load() != 0 {
					t.Fatalf("accepted interrupted attempt: %v", p)
				}
				return
			case "claimed-stop":
				attempt, err := r.st.AgentAttempt(ctx, r.child, req)
				if err != nil {
					t.Fatal(err)
				}
				relay, _, p := r.s.relays.join(ctx, ctx, r.child, turn.ID, attempt)
				if p != nil {
					t.Fatal(p)
				}
				defer relay.cancel()
				r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnStopped, Abandoned: true}, "ws")
				if got := <-relay.ended; !got.Abandoned {
					t.Fatal("assumed an inherited worker never saw this turn")
				}
				if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("still bound: %v", err)
				}
				return
			case "settled":
				r.joinAgentCompute(ctx, ended, "ws")
				storetest.Hold(t, r.st, activation)
				r.channel.SetComputeCoreReady(false)
				got, p := r.s.AgentDispatch(ctx, r.owner, req)
				if p != nil || !reflect.DeepEqual(got.Result, &ended) || r.s.relays.relay(turn.ID) != nil {
					t.Fatalf("lost answer: %+v %v", got.Result, p)
				}
				return
			case "legacy-running":
				r.exec(`UPDATE agents SET dispatch_digest=NULL WHERE id=?`, turn.ID)
				changed := req
				changed.Turn.Tools = contract.AgentTools
				if _, p := r.s.AgentDispatch(ctx, r.owner, changed); p == nil || p.Code != contract.ErrForbidden {
					t.Fatalf("escalated legacy grant: %v", p)
				}
			case "dead-after-start":
				// The fixture returns capacity for a live-only attach. The
				// worker could reopen HOME, but the old prompt died with it.
				if err := r.st.AgentFile(ctx, r.child, turn.ID, "native.jsonl", 0); err != nil {
					t.Fatal(err)
				}
			case "lost":
				host.resumeError <- providerhost.ErrConversationLost
			}
			lost := phase == "lost" || phase == "dead-after-start"
			done := make(chan *contract.AgentEndedRequest, 1)
			go func() {
				answer, p := r.s.AgentDispatch(ctx, r.owner, req)
				if p != nil {
					t.Error(p)
				}
				done <- answer.Result
			}()
			select {
			case msg := <-host.messages:
				if got := msg.Body.(contract.AgentTurn); lost || got.ID != turn.ID || got.Conversation.Generation != "original" {
					t.Fatalf("wrong delivery: %+v", got)
				}
				r.joinAgentCompute(ctx, ended, "ws")
				select {
				case host.disconnect <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			case <-r.channel.ComputeWake():
				if !lost {
					t.Fatal("unexpected abandonment")
				}
				jobs := r.takeAgentJobs(ctx)
				if _, p := r.s.ComputeAnswer(ctx, r.owner, contract.ComputeAnswerRequest{ID: jobs.ID, Workspace: "ws"}); p != nil {
					t.Fatal(p)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			got := <-done
			if lost {
				if got == nil || !got.Abandoned || got.Outcome != contract.TurnFailed || !strings.Contains(got.Error, "unknown") {
					t.Fatalf("loss: %+v", got)
				}
			} else if !reflect.DeepEqual(got, &ended) {
				t.Fatalf("answer: %+v", got)
			}
			if phase == "dead-after-start" {
				if host.fresh.Load()+host.resume.Load() != 0 {
					t.Fatal("tried to open HOME after losing the live worker")
				}
				return
			}
			if (host.fresh.Load() == 1) != (phase == "bound") || host.fresh.Load()+host.resume.Load() != 1 {
				t.Fatalf("starts=%d resumes=%d", host.fresh.Load(), host.resume.Load())
			}
		})
	}
}

func TestAgentDispatchColdCatalog(t *testing.T) {
	for _, mode := range []string{"load", "cancel", "held", "failed"} {
		t.Run(mode, func(t *testing.T) {
			r, run := capacityRig(t, "")
			turn := capacityTurn(r, run, "cold")
			req := contract.AgentDispatchRequest{Workspace: "compute", Turn: turn}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			host := &fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}
			r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return fixtureStream{messages: m, lost: lost}
			})
			gate := r.s.providerGate
			credentials := gate.credentials
			read, release := make(chan struct{}), make(chan struct{})
			gate.credentials = func(load context.Context) ([]model.Credential, error) {
				close(read)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if mode == "failed" {
					return nil, errors.New("proxy offline")
				}
				return credentials(load)
			}
			if mode == "held" {
				snapshot, err := r.st.ProviderActivations(ctx)
				if err != nil {
					t.Fatal(err)
				}
				storetest.Hold(t, r.st, snapshot.Providers[contract.ProviderOpenAI].Activation)
			} else {
				gate.models = nil
			}
			request, disconnect := context.WithCancel(ctx)
			defer disconnect()
			done := make(chan *contract.Error, 1)
			go func() { _, p := r.s.AgentDispatch(request, r.owner, req); done <- p }()
			select {
			case <-read:
				if mode == "held" {
					t.Fatal("waited on catalog for held provider")
				}
			case p := <-done:
				if mode != "held" || p == nil || !strings.Contains(p.Message, "provider held") {
					t.Fatalf("returned without load: %v", p)
				}
				return
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "cancel" {
				disconnect()
			} else {
				close(release)
			}
			select {
			case msg := <-host.messages:
				if mode != "load" || msg.Body.(contract.AgentTurn).ID != turn.ID {
					t.Fatalf("unexpected start: %+v", msg)
				}
				r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted}, "compute")
				select {
				case host.disconnect <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if p := <-done; p != nil {
					t.Fatal(p)
				}
			case p := <-done:
				if p == nil || mode == "load" || mode == "cancel" && p.Message != context.Canceled.Error() || mode == "failed" && p.Message != "proxy offline" {
					t.Fatalf("cold dispatch: %v", p)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// Unlike an engine shutdown, expiry of the last compute waiter's grace period
// still joins compute and retires a worker whose effects are unknown.
func TestOrphanedAgentSettlesAfterComputeLost(t *testing.T) {
	r, _, turn := agyAgentRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage)}
	r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	request, disconnect := context.WithCancel(ctx)
	defer disconnect()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.s.AgentDispatch(request, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn})
	}()
	select {
	case <-host.messages:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	relay := r.s.relays.relay(turn.ID)
	disconnect()
	<-done
	r.s.relays.mu.Lock()
	timer := relay.expiry
	if timer != nil {
		timer.Reset(0)
	}
	r.s.relays.mu.Unlock()
	if timer == nil {
		t.Fatal("no orphan deadline")
	}
	select {
	case <-r.channel.ComputeWake():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	jobs := r.takeAgentJobs(ctx)
	if _, p := r.s.ComputeAnswer(ctx, r.owner, contract.ComputeAnswerRequest{ID: jobs.ID, Workspace: "ws"}); p != nil {
		t.Fatal(p)
	}
	select {
	case <-relay.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := relay.answer.Result; got == nil || got.Outcome != contract.TurnStopped || !got.Abandoned {
		t.Fatalf("orphan result: %+v", got)
	}
	if _, err := r.st.AgentConversation(ctx, r.child, turn.Key()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("still bound: %v", err)
	}
}

func TestAgentRestartQueuesNextTurnOnClaimedGeneration(t *testing.T) {
	r, run := capacityRig(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	session, err := r.st.Session(ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(key string) (contract.AgentDispatchRequest, store.Conversation) {
		t.Helper()
		req := contract.AgentDispatchRequest{Workspace: "compute", Turn: capacityTurn(r, run, key)}
		bound, p := r.s.admitAgent(ctx, session, req, key)
		if p != nil {
			t.Fatal(p)
		}
		return req, bound
	}
	first, a := bind("first")
	if _, err := r.st.ClaimWorker(ctx, r.s.runtimeTarget(session, first.Turn.Key(), a).binding, a.Turn); err != nil {
		t.Fatal(err)
	}
	r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: first.Turn.ID, Outcome: contract.TurnCompleted}, "compute")
	r.nodeEnd(run, "first", contract.Workflow2NodeDone, `"ok"`)
	second, b := bind("second")
	if a.Generation != b.Generation {
		t.Fatal("did not reuse the worker")
	}
	host := &fullAgentHost{fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}}
	host.full.Store(true)
	r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	done := make(chan *contract.AgentEndedRequest, 1)
	go func() {
		got, p := r.s.AgentDispatch(ctx, r.owner, second)
		if p != nil {
			t.Error(p)
		}
		done <- got.Result
	}()
	waitFor(t, func() bool { return host.resume.Load() == 1 })
	host.full.Store(false)
	select {
	case m := <-host.messages:
		if got := m.Body.(contract.AgentTurn); got.ID != second.Turn.ID || got.Conversation.Generation != a.Generation {
			t.Fatalf("wrong attempt: %+v", got)
		}
	case <-r.channel.ComputeWake():
		t.Fatal("abandoned second turn after capacity refusal")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	r.joinAgentCompute(ctx, contract.AgentEndedRequest{ID: second.Turn.ID, Outcome: contract.TurnCompleted}, "compute")
	select {
	case host.disconnect <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := <-done; got == nil || got.Outcome != contract.TurnCompleted || host.fresh.Load() != 0 || host.resume.Load() != 2 {
		t.Fatalf("outcome %+v starts=%d resumes=%d", got, host.fresh.Load(), host.resume.Load())
	}
}
