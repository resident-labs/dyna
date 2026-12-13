package engine

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

type fixtureRuntime struct {
	links      atomic.Int32
	resume     atomic.Int32
	disconnect chan struct{}
	messages   chan contract.BoxMessage
}
type fixtureStream struct {
	http.Handler
	messages <-chan contract.BoxMessage
	lost     func()
}

func (f *fixtureRuntime) Serve(ctx context.Context, _ private.Activation, _ contract.SessionID, _ string, h http.Handler) error {
	f.links.Add(1)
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
	return f.Serve(ctx, a, id, g, h)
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
	sid := startOn(t, s, room, "worker", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	actions := NewAccountActions(s, nil, nil)
	if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: "p", Provider: "codex", Record: []byte("{}")}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.store.BindAccount(ctx, "a", "p", contract.ProviderOpenAI, "first"); err != nil {
		t.Fatal(err)
	}
	actions.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{{ID: "p", State: model.CredentialConnected, Models: []string{"m"}}}, nil
	}
	_, activation, err := s.store.BeginProviderSwitch(ctx, contract.ProviderOpenAI, "a", s.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.PublishProviderActivation(ctx, activation, s.now()); err != nil {
		t.Fatal(err)
	}
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute: %+v %v", hello, p)
	}
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}
	s.SetRuntime(ctx, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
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
	if _, problem := s.DeliveryDone(ctx, caller, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "again", Mentions: []string{"worker"}}); problem != nil {
		t.Fatal(problem)
	}
	steer := model().(contract.TurnSteer)
	cancel()
	for range compute {
	}
	connect(ctx)
	if got := model().(contract.TurnStart); got.Turn != start.Turn || got.Inputs[0].Delivery != start.Inputs[0].Delivery {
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
	target := runtimeTarget{generation: "one", workspace: "compute", serve: func(context.Context, <-chan contract.BoxMessage) error { return lost }}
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
