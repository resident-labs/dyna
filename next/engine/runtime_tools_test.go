package engine

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func directTurn(t *testing.T) (*Service, private.Conversation, contract.TurnID) {
	t.Helper()
	ctx := t.Context()
	s, room, _, _ := agySetup(t)
	s.now = time.Now
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	activation := activateTestModel(t, s)
	if _, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{Workspace: "compute", Conversations: true, ComputeOnly: true}); p != nil {
		t.Fatal(p)
	}
	wakeSession(t, s, ctx, room, sid)
	event, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	event.Time = event.Time.Add(time.Second)
	d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "turn_direct", event, false, false, "")
	if err != nil || d.Turn != "turn_direct" {
		t.Fatalf("dispatch %s: %v", d.Turn, err)
	}
	c := private.Conversation{Session: sid, Room: room, Generation: d.Conversation.Generation, Workspace: d.Conversation.Workspace, Activation: activation, Model: d.Conversation.Model}
	return s, c, d.Turn
}

func TestRuntimeSealJoinsDirectCalls(t *testing.T) {
	s, c, turn := directTurn(t)
	ctx := t.Context()
	started, release := make(chan struct{}), make(chan struct{})
	pending := make(chan *contract.Error, 1)
	go func() {
		_, p := s.RuntimeTool(ctx, c, contract.ToolRequest{Turn: turn, Call: "first"}, func() ([]byte, *contract.Error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, nil
		})
		pending <- p
	}()
	select {
	case <-started:
	case p := <-pending:
		t.Fatalf("never started: %v", p)
	case <-time.After(5 * time.Second):
		t.Fatal("no invocation")
	}
	// Mark first, then use the same idempotent settlement barrier as a retried output.
	if err := s.store.SealRuntimeTools(ctx, c.Session, turn); err != nil {
		t.Fatal(err)
	}
	if _, p := s.RuntimeTool(ctx, c, contract.ToolRequest{Turn: turn, Call: "late"}, func() ([]byte, *contract.Error) { t.Fatal("ran after seal"); return nil, nil }); p == nil {
		t.Fatal("accepted after seal")
	}
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := s.sealRuntimeTools(limited, c.Session, turn); err != context.DeadlineExceeded {
		t.Fatalf("did not join running call: %v", err)
	}
	close(release)
	if p := <-pending; p != nil {
		t.Fatal(p)
	}
	if err := s.sealRuntimeTools(ctx, c.Session, turn); err != nil {
		t.Fatal(err)
	}
}
