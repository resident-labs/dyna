package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A connected workspace serves its own operations while the model receives its
// start, steering input and stop on a distinct connection. A compute reconnect
// replays the same turn, not a new model selection from a later profile.
func TestRuntimeTurnsStayOffTheComputeChannel(t *testing.T) {
	s, room, sid, ctx := setup(t)
	caller := boxCaller(sid)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	runtime := make(chan contract.BoxMessage)
	var bound contract.TurnID
	s.runtimeFor = func(_ context.Context, id contract.SessionID, turn contract.TurnID) (runtimeTarget, error) {
		if id != sid || turn == "" || bound != "" && turn != bound {
			return runtimeTarget{}, errors.New("wrong conversation")
		}
		bound = turn
		return runtimeTarget{generation: "one", serve: func(ctx context.Context, messages <-chan contract.BoxMessage) error {
			for {
				select {
				case m := <-messages:
					select {
					case runtime <- m:
					case <-ctx.Done():
						return ctx.Err()
					}
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}}, nil
	}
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
		case m := <-runtime:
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
	case m := <-runtime:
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
	for _, stage := range []string{"lookup", "connect"} {
		t.Run(stage, func(t *testing.T) {
			s, _, sid, ctx := setup(t)
			s.runtimeFor = func(context.Context, contract.SessionID, contract.TurnID) (runtimeTarget, error) {
				lost := errors.New("runtime unavailable")
				if stage == "lookup" {
					return runtimeTarget{}, lost
				}
				return runtimeTarget{generation: "one", serve: func(context.Context, <-chan contract.BoxMessage) error { return lost }}, nil
			}
			ch, problem := testChannel(t, s, ctx, boxCaller(sid))
			if problem != nil {
				t.Fatal(problem)
			}
			select {
			case m, ok := <-ch:
				if ok {
					t.Fatalf("sent %T to compute", m.Body)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("dispatch did not observe failure")
			}
		})
	}
}
