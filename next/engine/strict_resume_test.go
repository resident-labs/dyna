package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

// A worker that returned provider.ErrStateLost joined its child and exited
// without parking. The supervisor must refuse a strict reattach to its key.
type lostWorker struct{ fixtureRuntime }

func (f *lostWorker) Resume(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	f.resume.Add(1)
	return providerhost.ErrConversationLost
}

func TestLostWorkerRetiresTheTurnBeforeTheNextDelivery(t *testing.T) { testLostWorker(t, false) }

func TestExpiredParkDoesNotLoseNewInput(t *testing.T) { testLostWorker(t, true) }

func testLostWorker(t *testing.T, expired bool) {
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	activation := activateTestModel(t, s)
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute: %+v %v", hello, p)
	}
	host := &lostWorker{fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}}
	s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	compute, p := testChannel(t, s, ctx, caller)
	if p != nil {
		t.Fatal(p)
	}
	box := newComputeBox(t, s, sid, "compute")
	box.serve(ctx, compute)
	send := func(text string) contract.TurnStart {
		t.Helper()
		if _, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: text, Mentions: []string{"split"}}); p != nil {
			t.Fatal(p)
		}
		select {
		case msg := <-host.messages:
			return msg.Body.(contract.TurnStart)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return contract.TurnStart{}
		}
	}
	const task = "append once"
	first := send(task)
	binding := private.Conversation{Session: sid, Room: room, Generation: first.Conversation.Generation, Workspace: "compute", Model: first.Model, Activation: activation}
	if expired {
		if _, p := s.RuntimeTurnOutput(ctx, binding, contract.TurnOutputRequest{Turn: first.Turn, Outcome: contract.TurnCompleted, Final: "ok"}); p != nil {
			t.Fatal(p)
		}
		h, ok := s.lookupSession(sid)
		if !ok {
			t.Fatal("no live session")
		}
		h.DetachRuntime()
		h.Unlock()
		next := send("new work")
		if host.resume.Load() != 1 || next.Conversation.Generation != string(next.Turn) || next.Conversation.Recovery == "" || len(next.Inputs) != 1 || !strings.Contains(next.Inputs[0].Text, "new work") {
			t.Fatalf("expired park lost new input: %+v", next)
		}
		binding.Generation = next.Conversation.Generation
		if _, p := s.RuntimeTurnOutput(ctx, binding, contract.TurnOutputRequest{Turn: next.Turn, Outcome: contract.TurnCompleted, Final: "done"}); p != nil {
			t.Fatal(p)
		}
		if n := rows(t, s.store, "SELECT count(*) FROM turns WHERE session=?", sid); n != 2 {
			t.Fatalf("got %d turns, want original and one new turn on same activation", n)
		}
		return
	}
	// A side effect reached compute, but the worker disappeared before its delivery receipt.
	if got, problem := tool(ctx, s, binding, toolRequest(first.Turn, "write", "write", map[string]string{"path": "effect", "content": "done"})); problem != nil || got.Error != "" || got.IsError {
		t.Fatalf("write: %+v %v", got, problem)
	}
	select {
	case host.disconnect <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitFor(t, func() bool {
		c, err := s.store.SessionConversation(ctx, sid)
		return err == nil && c.Generation != binding.Generation
	})
	events, err := s.store.Events(ctx, room, 0, 100, []contract.EventType{contract.TurnEnded{}.EventType()})
	if err != nil || len(events) != 1 {
		t.Fatalf("terminal events: %d %v", len(events), err)
	}
	if end := events[0].Body.(contract.TurnEnded); end.Turn != first.Turn || end.Outcome != contract.TurnFailed || end.Cause != contract.CauseInterrupted {
		t.Fatalf("lost turn: %+v", end)
	}
	if _, problem := s.RuntimeDeliveryDone(ctx, binding, first.Turn, contract.DeliveryDoneRequest{Delivery: first.Inputs[0].Delivery}); problem == nil {
		t.Fatal("late receipt accepted")
	}
	next := send("check progress")
	if next.Turn == first.Turn || next.Conversation.Generation == binding.Generation || next.Conversation.Recovery == "" || host.resume.Load() != 1 {
		t.Fatalf("recovery: %+v", next)
	}
	for _, input := range next.Inputs {
		if strings.Contains(input.Text, task) {
			t.Fatal("replayed an ambiguous operation")
		}
	}
}
