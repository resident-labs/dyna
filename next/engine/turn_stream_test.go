package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

type fixtureRuntime struct {
	resumeError chan error
	links       atomic.Int32
	resume      atomic.Int32
	disconnect  chan struct{}
	messages    chan contract.BoxMessage
}

type fixtureStream struct {
	http.Handler
	messages <-chan contract.BoxMessage
	lost     func()
}

func (f *fixtureRuntime) Serve(ctx context.Context, _ private.Activation, _ contract.SessionID, _ string, h http.Handler) error {
	f.links.Add(1)
	providerhost.LinkReady(ctx)
	stream := h.(fixtureStream)
	for {
		select {
		case m := <-stream.messages:
			select {
			case f.messages <- m:
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-f.disconnect:
			stream.lost()
			return providerhost.ErrDisconnected
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (f *fixtureRuntime) Resume(ctx context.Context, a private.Activation, id contract.SessionID, g string, h http.Handler) error {
	f.resume.Add(1)
	select {
	case err := <-f.resumeError:
		return err
	default:
	}
	return f.Serve(ctx, a, id, g, h)
}

// A fixture worker is live only while its link is: behind the line it would need a slot.
func (f *fixtureRuntime) Reattach(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return providerhost.ErrCapacity
}

func (f *fixtureRuntime) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

// A connected workspace serves its own operations while the model receives its
// start, steering input and stop on a distinct connection. A compute reconnect
// replays the same turn, not a new model selection from a later profile.
func TestRuntimeTurnsStayOffTheComputeChannel(t *testing.T) {
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	activation := activateTestModel(t, s)
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute: %+v %v", hello, p)
	}
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{}), resumeError: make(chan error, 1)}
	s.SetRuntime(ctx, ctx, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		if c.Session != sid || c.Agent != "" || c.Activation != activation || c.Model.ID != "m" {
			t.Errorf("unexpected binding %+v", c)
		}
		return fixtureStream{messages: m, lost: lost}
	})
	wakeSession(t, s, ctx, room, sid)
	var compute <-chan contract.BoxMessage
	connect := func(ctx context.Context) {
		t.Helper()
		var problem *contract.Error
		compute, problem = testChannel(t, s, ctx, caller)
		if problem != nil {
			t.Fatal(problem)
		}
	}
	model := func() contract.BoxMessageBody {
		t.Helper()
		select {
		case m := <-host.messages:
			return m.Body
		case m := <-compute:
			t.Fatalf("unexpected compute message: %T", m.Body)
		case <-time.After(5 * time.Second):
			t.Fatal("no runtime message")
		}
		return nil
	}
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	connect(first)
	start := model().(contract.TurnStart)
	binding := private.Conversation{Session: sid, Room: room, Generation: start.Conversation.Generation, Workspace: "compute", Model: start.Model, Activation: activation}
	if hello, problem := s.RuntimeHello(ctx, binding); problem != nil || start.Instructions == "" || start.Instructions != hello.Instructions {
		t.Fatalf("turn and runtime hello must carry the same preamble: %v", problem)
	}
	if _, problem := s.RuntimeDeliveryDone(ctx, binding, start.Turn, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "again", Mentions: []string{"split"}}); problem != nil {
		t.Fatal(problem)
	}
	steer := model().(contract.TurnSteer)
	cancel()
	for range compute {
	}
	connect(ctx)
	if got := model().(contract.TurnStart); start.Replay || !got.Replay || got.Turn != start.Turn || got.Inputs[0].Delivery != start.Inputs[0].Delivery {
		t.Fatalf("replay: %+v", got)
	}
	if got := model().(contract.TurnSteer); got.Input.Delivery != steer.Input.Delivery {
		t.Fatalf("steer: %+v", got)
	}
	if host.links.Load() != 1 {
		t.Fatalf("compute reconnect replaced provider link: %d", host.links.Load())
	}
	select {
	case host.disconnect <- struct{}{}:
	case <-time.After(3 * time.Second):
		t.Fatal("no link")
	}
	if replay := model().(contract.TurnStart); replay.Turn != start.Turn || replay.Conversation.Generation != start.Conversation.Generation {
		t.Fatalf("different replay: %+v", replay)
	}
	if got := model().(contract.TurnSteer); got.Input.Delivery != steer.Input.Delivery || host.links.Load() != 2 || host.resume.Load() != 1 {
		t.Fatalf("expected one exact reattach: %+v", got)
	}
	handle, ok := s.lookupSession(sid)
	if !ok {
		t.Fatal("session lost")
	}
	ask, _ := handle.Channel().AskStats()
	handle.Unlock()
	select {
	case m := <-compute:
		if got, ok := m.Body.(contract.BoxStatsAsk); !ok || got.Ask != ask {
			t.Fatalf("compute: %#v", m.Body)
		}
	case m := <-host.messages:
		t.Fatalf("sent compute work to model: %T", m.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("compute stopped reading")
	}
	if _, problem := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid}); problem != nil {
		t.Fatal(problem)
	}
	if stop := model().(contract.TurnStop); stop.Turn != start.Turn {
		t.Fatalf("stop: %+v", stop)
	}
	// Even a second disconnect followed by a failed lookup must preserve
	// the worker and the committed stop. Only explicit loss can retire it.
	host.resumeError <- errors.New("could not confirm provider container presence")
	select {
	case host.disconnect <- struct{}{}:
	case <-time.After(3 * time.Second):
		t.Fatal("no second link")
	}
	if replay := model().(contract.TurnStart); replay.Turn != start.Turn || replay.Conversation.Generation != binding.Generation {
		t.Fatalf("different replay during stop: %+v", replay)
	}
	if stop := model().(contract.TurnStop); stop.Turn != start.Turn || host.resume.Load() != 3 || host.links.Load() != 3 {
		t.Fatalf("lost stop after reattach: %+v", stop)
	}
	if got := model().(contract.TurnSteer); got.Input.Delivery != steer.Input.Delivery {
		t.Fatalf("steer after reattach: %+v", got)
	}
	host.resumeError <- providerhost.ErrConversationLost
	select {
	case host.disconnect <- struct{}{}:
	case <-time.After(3 * time.Second):
		t.Fatal("no third link")
	}
	select {
	case message := <-compute:
		request, ok := message.Body.(contract.ComputeCall)
		if !ok || !request.Jobs || request.Turn != start.Turn || request.Workspace != "compute" {
			t.Fatalf("want job snapshot: %+v", message)
		}
		if _, problem := s.ComputeAnswer(ctx, caller, contract.ComputeAnswerRequest{ID: request.ID, Workspace: "compute", Jobs: []contract.ShellJobID{"job_saved"}}); problem != nil {
			t.Fatal(problem)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no job snapshot")
	}
	// The lost turn surrenders its generation; the steer it left keeps its wake, so the next turn may already hold a fresh one.
	waitFor(t, func() bool {
		c, err := s.store.SessionConversation(ctx, sid)
		return err == nil && c.Generation != binding.Generation
	})
	if _, problem := s.RuntimeDeliveryDone(ctx, binding, start.Turn, contract.DeliveryDoneRequest{Delivery: steer.Input.Delivery}); problem == nil {
		t.Fatal("late receipt accepted")
	}
	wakeSession(t, s, ctx, room, sid)
	next := model().(contract.TurnStart)
	if next.Turn == start.Turn || next.Conversation.Generation == binding.Generation || !strings.Contains(next.Conversation.Recovery, "Outstanding jobs reported: 1") || host.resume.Load() != 4 {
		t.Fatalf("recovery: %+v", next)
	}
	for _, input := range next.Inputs {
		if input.Delivery == steer.Input.Delivery && strings.Contains(input.Text, "again") {
			t.Fatal("replayed an unconfirmed operation")
		}
	}
}

func TestRuntimeFailureNeverReroutesATurnToCompute(t *testing.T) {
	h, _ := live.New(nil).CreateSession("session")
	channel := live.NewChannel(func() {})
	if !h.Lock() {
		t.Fatal("no session")
	}
	h.SetChannel(channel)
	h.Unlock()
	compute := make(chan contract.BoxMessage, 1)
	stream := turnStream{handle: h, channel: channel, compute: compute}
	lost := errors.New("runtime lost")
	target := runtimeTarget{binding: private.Conversation{Generation: "one", Workspace: "compute"}, serve: func(context.Context, <-chan contract.BoxMessage, *runtimeAdmission) error { return lost }}
	if err := stream.bind(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	if err := stream.send(t.Context(), contract.TurnStart{}); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if err := stream.bind(t.Context(), runtimeTarget{}); err == nil {
		t.Fatal("runtime disappeared into compute")
	}
	if len(compute) != 0 {
		t.Fatal("model work reached compute")
	}
}

// Shutdown need not cancel compute's HTTP request first. Losing the link in
// this order must not fail the turn or settle the workspace on the way out.
func TestRuntimeShutdownResumesCommittedWorker(t *testing.T) {
	for _, h := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy} {
		t.Run(string(h), func(t *testing.T) { testRuntimeShutdownResume(t, h) })
	}
}

func testRuntimeShutdownResume(t *testing.T, h contract.Harness) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	var sid contract.SessionID
	var activation private.Activation
	if h == contract.HarnessAgy {
		if err := s.store.AddAgyAccount(ctx, "acct", "fixture", s.now()); err != nil {
			t.Fatal(err)
		}
		activation = storetest.ActivateIsolatedAgy(t, s.store, "acct")
		sid = startOn(t, s, room, "split", "gem", "hermeslab")
		sqlExec(t, s.store, "UPDATE boxes SET state='ready' WHERE session=?", sid)
	} else {
		sid = startOn(t, s, room, "split", "other", "host")
		readySession(t, s, sid)
		activation = activateTestModel(t, s)
	}
	caller := boxCaller(sid)
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
		t.Fatal(p)
	}
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage)}
	connect := func(s *Service, lifetime, links context.Context) (<-chan contract.BoxMessage, contract.TurnStart) {
		t.Helper()
		s.SetRuntime(lifetime, links, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
			return fixtureStream{messages: m, lost: lost}
		})
		compute, problem := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, oldBinary)
		if problem != nil {
			t.Fatal(problem)
		}
		t.Cleanup(func() {
			for range compute {
			}
		})
		select {
		case message := <-host.messages:
			start := message.Body.(contract.TurnStart)
			if !strings.HasPrefix(start.Instructions, prompt.SessionPrefix+"\n\n") || strings.Contains(start.Instructions, "tool_search") {
				t.Errorf("wrong five-tool session prefix for %s", h)
			}
			recovered, p := s.ContextPrompt(ctx, caller, contract.ContextPromptRequest{Section: contract.ContextPreamble, Turn: start.Turn, Workspace: "compute"})
			if p != nil || len(recovered.Sections) != 1 || recovered.Sections[0].Text != start.Instructions {
				t.Fatalf("recovered preamble differs from %s turn start: %v", h, p)
			}
			return compute, start
		case message := <-compute:
			t.Fatalf("sent %T to compute instead of resuming the worker", message.Body)
		case <-time.After(5 * time.Second):
			t.Fatal("no runtime start")
		}
		return nil, contract.TurnStart{}
	}
	wakeSession(t, s, ctx, room, sid)
	lifetime, shutdown := context.WithCancel(ctx)
	defer shutdown()
	links, disconnect := context.WithCancel(ctx)
	defer disconnect()
	compute, first := connect(s, lifetime, links)
	binding := private.Conversation{Session: sid, Room: room, Generation: first.Conversation.Generation, Workspace: "compute", Model: first.Model, Activation: activation}
	hello, problem := s.RuntimeHello(ctx, binding)
	if problem != nil {
		t.Fatal(problem)
	}
	if h == contract.HarnessAgy {
		if hello.SessionPrefix != prompt.SessionPrefix || !strings.HasPrefix(first.Instructions, hello.SessionPrefix+"\n\n") || strings.Contains(hello.SessionPrefix, "# Your role") {
			t.Fatal("native prefix must be the common, role-independent start of the preamble")
		}
	} else if hello.SessionPrefix != "" {
		t.Fatal("only ordinary AGY sessions need an extra native prefix")
	}
	if _, p := s.RuntimeDeliveryDone(ctx, binding, first.Turn, contract.DeliveryDoneRequest{Delivery: first.Inputs[0].Delivery}); p != nil {
		t.Fatal(p)
	}
	shutdown()
	// SIGTERM alone must not tear down the connection carrying the model.
	handle, ok := s.live.LookupSession(sid)
	if !ok || !handle.Lock() {
		t.Fatal("missing live session")
	}
	link := handle.Runtime()
	handle.Unlock()
	select {
	case link.Messages <- contract.BoxMessage{Body: contract.TurnStop{}}:
	case <-link.Done:
		t.Fatal("worker disconnected before drain")
	case <-time.After(5 * time.Second):
		t.Fatal("worker link stalled")
	}
	select {
	case <-host.messages:
	case <-link.Done:
		t.Fatal("worker disconnected during drain")
	case <-time.After(5 * time.Second):
		t.Fatal("worker link stalled")
	}
	disconnect()
	select {
	case message, open := <-compute:
		if open {
			t.Fatalf("shutdown sent %T to compute", message.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("compute did not disconnect")
	}
	next := New(s.store, fakeBoxes{}, s.profiles, s.now)
	// The old compute process reconnects without a new hello. Its only input
	// is already read, so a catalog refresh won't wake it to retry the start.
	next.SetBinary(newBinary)
	next.providerGate.loading = &catalogLoad{done: make(chan struct{})}
	if resp, p := next.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid}); p != nil || !resp.Stopping {
		t.Fatalf("stop: %+v %v", resp, p)
	}
	compute, resumed := connect(next, ctx, ctx)
	if host.links.Load() != 2 || host.resume.Load() != 1 || first.Turn != resumed.Turn || *first.Conversation != *resumed.Conversation {
		t.Fatalf("expected one strict resume of %+v; got %+v", first, resumed)
	}
	select {
	case message := <-host.messages:
		if stop, ok := message.Body.(contract.TurnStop); !ok || stop.Turn != first.Turn {
			t.Fatalf("expected committed stop; got %+v", message.Body)
		}
	case message := <-compute:
		t.Fatalf("sent %T to compute instead of stopping the worker", message.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("no runtime stop")
	}
}

func TestRuntimePreflightStopCanFinishBeforeChannelReopens(t *testing.T) {
	for _, granted := range []bool{false, true} {
		s, c, turn := directTurn(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := s.store.ClaimWorker(ctx, c, turn); err != nil {
			t.Fatal(err)
		}

		out := contract.TurnOutputRequest{Turn: turn, AwaitReplay: true, Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed, Error: "image preflight failed"}
		if _, p := s.RuntimeTurnOutput(ctx, c, out); p == nil || p.Code != contract.ErrUnavailable {
			t.Fatalf("accepted before context grant: %v", p)
		}
		if _, _, err := s.store.RequestTurnStop(ctx, c.Session, s.now()); err != nil {
			t.Fatal(err)
		}
		if granted {
			if p := s.GrantRuntimeContext(ctx, c, turn); p != nil {
				t.Fatal(p)
			}
		}
		host := &fixtureRuntime{messages: make(chan contract.BoxMessage, 2)}
		s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
			return fixtureStream{messages: m, lost: lost}
		})
		messages, p := testChannel(t, s, ctx, boxCaller(c.Session))
		if p != nil {
			t.Fatal(p)
		}
		newComputeBox(t, s, c.Session, c.Workspace).serve(ctx, messages)
		if _, p := s.RuntimeTurnOutput(ctx, c, out); !granted && (p == nil || p.Code != contract.ErrUnavailable) || granted && p != nil {
			t.Fatalf("granted=%t: %v", granted, p)
		}
	}
}
