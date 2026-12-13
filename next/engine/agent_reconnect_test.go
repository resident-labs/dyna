package engine

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestAgentRelayAdmissionAndReconnectWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r agentRelays
		join := func(dispatched bool) (*agentRelay, bool) {
			t.Helper()
			relay, start, p := r.join(t.Context(), "box", "attempt", [32]byte{}, dispatched)
			if p != nil {
				t.Fatal(p)
			}
			return relay, start
		}
		original, start := join(false)
		if !start {
			t.Fatal("never admitted")
		}
		// A second request sees no durable claim yet, but cannot start again.
		other, start := join(false)
		if start || other != original {
			t.Fatal("duplicate admission")
		}
		r.leave(original)
		time.Sleep(2 * computeLost)
		r.leave(other)
		time.Sleep(computeLost / 2)
		retry, start := join(true)
		time.Sleep(computeLost)
		if start || retry != original || original.ctx.Err() != nil {
			t.Fatal("a lost request cut off the live waiter")
		}
		r.leave(retry)
		time.Sleep(computeLost + time.Second)
		if original.ctx.Err() == nil {
			t.Fatal("orphan outlived reconnect window")
		}
		r.finish(original, contract.AgentDispatchResponse{Result: &contract.AgentEndedRequest{ID: "attempt", Abandoned: true}}, nil)
		time.Sleep(computeLost / 2)
		retry, start = join(true)
		if start || retry != original || retry.answer.Result == nil {
			t.Fatal("lost terminal answer")
		}
		r.leave(retry)
		time.Sleep(computeLost/2 + time.Second)
		if r.relay("attempt") != nil {
			t.Fatal("reading a result extended its lifetime")
		}
		if _, _, p := r.join(t.Context(), "box", "attempt", [32]byte{}, true); p == nil || p.Code != contract.ErrConflict {
			t.Fatalf("replayed after expiry: %v", p)
		}
	})
}

func TestAgentRelayReservesRoomForStop(t *testing.T) {
	s := new(Service)
	ctx := t.Context()
	caller := asSession("box")
	relay, _, _ := s.relays.join(ctx, caller.Session, "attempt", [32]byte{}, false)
	relay.messages <- contract.BoxMessage{Body: contract.AgentTurn{ID: relay.id}}
	relay.ready = true
	if ready := s.relays.ready(caller.Session); len(ready) != 1 || ready[0] != relay.id || len(s.relays.ready("other")) != 0 {
		t.Fatalf("wrong controls on reconnect: %v", ready)
	}
	input := contract.AgentControlRequest{ID: relay.id, Text: "steer"}
	for range 16 {
		if _, p := s.AgentControl(ctx, caller, input); p != nil {
			t.Fatal(p)
		}
	}
	if _, p := s.AgentControl(ctx, caller, input); p == nil {
		t.Fatal("steer took the last slot")
	}
	if _, p := s.AgentControl(ctx, caller, contract.AgentControlRequest{ID: relay.id, Stop: true}); p != nil {
		t.Fatal(p)
	}
	if _, p := s.AgentControl(ctx, caller, input); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("control after stop: %v", p)
	}
	if ready := s.relays.ready(caller.Session); len(ready) != 0 {
		t.Fatalf("reopened controls after stop: %v", ready)
	}
	<-relay.messages
	for range 16 {
		if m := <-relay.messages; m.Body.(contract.Workflow2Steer).Text != input.Text {
			t.Fatalf("wrong steer: %+v", m)
		}
	}
	if m := <-relay.messages; m.Body.(contract.AgentStop).ID != relay.id {
		t.Fatalf("wrong stop: %+v", m)
	}
}
