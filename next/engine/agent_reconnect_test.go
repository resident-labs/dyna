package engine

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestAgentRelayAdmissionAndReconnectWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r agentRelays
		join := func(dispatched bool) (*agentRelay, bool) {
			t.Helper()
			relay, start, p := r.join(t.Context(), t.Context(), "box", "attempt", store.AgentAttempt{Dispatched: dispatched})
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
		if _, _, p := r.join(t.Context(), t.Context(), "box", "attempt", store.AgentAttempt{Dispatched: true}); p == nil || p.Code != contract.ErrConflict {
			t.Fatalf("replayed after expiry: %v", p)
		}
	})
}

func TestAgentRelayReservesRoomForStop(t *testing.T) {
	s := new(Service)
	ctx := t.Context()
	caller := asSession("box")
	relay, _, _ := s.relays.join(ctx, ctx, caller.Session, "attempt", store.AgentAttempt{})
	relay.messages <- contract.BoxMessage{Body: contract.AgentTurn{ID: relay.id}}
	relay.ready, relay.launched = true, true
	if ready := s.relays.ready(caller.Session); len(ready) != 1 || !ready[relay.id] || len(s.relays.ready("other")) != 0 {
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

func TestAgentRelayReadySurvivesBlockedBoxPump(t *testing.T) {
	r := newWF2Rig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	open := func(id contract.AgentID) *agentRelay {
		relay, _, _ := r.s.relays.join(ctx, ctx, r.child, id, store.AgentAttempt{})
		r.s.relays.mu.Lock()
		relay.ready, relay.launched = true, true
		r.s.relays.mu.Unlock()
		return relay
	}
	// An already-ready relay is restored without depending on an earlier wake.
	open("marker")
	out, p := r.s.BoxChannel(contract.WithComputeCoreReady(ctx, true), r.owner, "")
	if p != nil {
		cancel()
		t.Fatal(p)
	}
	defer func() {
		cancel()
		for range out {
		}
	}()
	for {
		msg, ok := <-out
		if !ok {
			t.Fatal("box disconnected before marker")
		}
		if ready, ok := msg.Body.(contract.AgentReady); ok && ready.ID == "marker" {
			break
		}
	}
	// Don't read again until the ordinary message queue is saturated and
	// more than a queue's worth of agents have opened their controls.
	for r.s.sendAgent(r.child, contract.AgentStop{ID: "busy"}) {
	}
	pending := make(map[contract.AgentID]*agentRelay)
	for i := range 32 {
		id := contract.AgentID(fmt.Sprintf("turn%d", i))
		pending[id] = open(id)
		r.s.wakeAgentReady(r.child)
	}
	for len(pending) > 0 {
		msg, ok := <-out
		if !ok {
			t.Fatalf("%d agents never became ready", len(pending))
		}
		ready, ok := msg.Body.(contract.AgentReady)
		if !ok {
			continue
		}
		relay := pending[ready.ID]
		if relay == nil {
			t.Fatalf("unexpected ready: %s", ready.ID)
		}
		delete(pending, ready.ID)
		if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: ready.ID, Text: "next"}); p != nil {
			t.Fatal(p)
		}
		if _, p := r.s.AgentControl(ctx, r.owner, contract.AgentControlRequest{ID: ready.ID, Stop: true}); p != nil {
			t.Fatal(p)
		}
		if (<-relay.messages).Body.(contract.Workflow2Steer).Text != "next" || (<-relay.messages).Body.(contract.AgentStop).ID != ready.ID {
			t.Fatal("lost controls")
		}
	}
}
