package engine

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

type incidentHost struct {
	fakeRuntimes
	lost      private.Activation
	failFirst bool
	fault     chan struct{}
	messages  chan incidentMessage
}
type incidentMessage struct {
	binding private.Conversation
	body    contract.BoxMessageBody
}
type incidentStream struct {
	fixtureStream
	binding private.Conversation
}

func (h *incidentHost) Serve(ctx context.Context, a private.Activation, _ contract.SessionID, _ string, handler http.Handler) error {
	stream := handler.(incidentStream)
	var fault <-chan struct{}
	if a == h.lost {
		if h.failFirst {
			return providerhost.ErrRuntimeLost
		}
		fault = h.fault
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-fault:
			return providerhost.ErrDisconnected
		case m := <-stream.messages:
			select {
			case h.messages <- incidentMessage{stream.binding, m.Body}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}
func (h *incidentHost) Resume(ctx context.Context, a private.Activation, id contract.SessionID, g string, handler http.Handler) error {
	if a == h.lost {
		return providerhost.ErrRuntimeLost
	}
	return h.Serve(ctx, a, id, g, handler)
}
func (*incidentHost) Reattach(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return providerhost.ErrCapacity
}
func (*incidentHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

func TestRuntimeLossWakesOwnerDM(t *testing.T) {
	for _, phase := range []string{"before-admission", "after-tool", "peer-recovered", "peer-start-failed"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			s, room, _, _ := agySetup(t)
			s.now = time.Now
			sid := startOn(t, s, room, "incident", "other", "host")
			readySession(t, s, sid)
			a := activateTestModel(t, s)
			h := &incidentHost{fakeRuntimes: fakeRuntimes{names: map[contract.AccountProvider]private.Activation{a.Provider: a}}, lost: a, failFirst: phase == "before-admission", fault: make(chan struct{}), messages: make(chan incidentMessage, 4)}
			s.providerGate.SetProviderRuntimes(h, contract.HarnessPig)
			s.SetRuntime(ctx, ctx, h, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return incidentStream{fixtureStream{messages: m, lost: lost}, c}
			})
			caller := boxCaller(sid)
			if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
				t.Fatal(p)
			}
			b := newComputeBox(t, s, sid, "compute")
			messages, p := testChannel(t, s, ctx, caller)
			if p != nil {
				t.Fatal(p)
			}
			b.serve(ctx, messages)
			wakeSession(t, s, ctx, room, sid)
			receive := func() (private.Conversation, contract.TurnStart) {
				t.Helper()
				select {
				case m := <-h.messages:
					return m.binding, m.body.(contract.TurnStart)
				case <-ctx.Done():
					var state string
					var wake int
					_ = s.store.Read().QueryRow("SELECT state,wake FROM deliveries WHERE to_id=? ORDER BY seq DESC LIMIT 1", sid).Scan(&state, &wake)
					t.Fatalf("no dispatch: state=%q wake=%d", state, wake)
					return private.Conversation{}, contract.TurnStart{}
				}
			}
			if !h.failFirst {
				c, start := receive()
				if _, p := s.RuntimeDeliveryDone(ctx, c, start.Turn, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery}); p != nil {
					t.Fatal(p)
				}
				if result, p := tool(ctx, s, c, toolRequest(start.Turn, "once", "bash", map[string]string{"command": "echo ran >> effects"})); p != nil || result.IsError || result.Error != "" {
					t.Fatal(result, p)
				}
				switch phase {
				case "peer-recovered":
					s.providerGate.recoverLostRuntime(ctx, a)
				case "peer-start-failed":
					// A peer starts a replacement. Our claim is rejected, but
					// the replacement fails before we can finish this turn.
					session, err := s.store.Session(ctx, sid)
					if err != nil {
						t.Fatal(err)
					}
					conv, err := s.store.SessionConversation(ctx, sid)
					if err != nil {
						t.Fatal(err)
					}
					before, attempt, err := s.store.BeginLostRuntimeSwitch(ctx, a, time.Now())
					if err != nil {
						t.Fatal(err)
					}
					_, held := s.store.ClaimWorker(ctx, c, start.Turn)
					if held != store.ErrConversationHeld {
						t.Fatal(held)
					}
					h.failStart = true
					if _, problem := s.providerGate.runSwitch(ctx, before, attempt, nil, switchRecover); problem == nil {
						t.Fatal("did not fail first replacement")
					}
					h.failStart = false
					if err := s.failRuntimeTurn(ctx, session, conv, held); err != nil {
						t.Fatal(err)
					}
					var wake, retry int64
					if err := s.store.Read().QueryRow("SELECT wake,runtime_retry FROM deliveries WHERE to_id=? ORDER BY seq DESC LIMIT 1", sid).Scan(&wake, &retry); err != nil {
						t.Fatal(err)
					}
					if wake != 1 || retry != a.Generation {
						t.Fatalf("peer startup failure lost DM wake: wake=%d runtime_retry=%d", wake, retry)
					}

					s.providerGate.recoverLostRuntime(ctx, a)
				}
				close(h.fault)
			}
			c, start := receive()
			if c.Activation.Account != a.Account || c.Activation.Generation <= a.Generation || len(start.Inputs) != 1 {
				t.Fatalf("wrong replacement: %+v %+v", c, start.Inputs)
			}
			if h.failFirst {
				if !strings.Contains(start.Inputs[0].Text, "wake") {
					t.Fatal("lost untouched prompt", start.Inputs)
				}
			} else {
				if strings.Contains(start.Inputs[0].Text, "wake") || !strings.Contains(start.Conversation.Recovery, "Outstanding jobs") {
					t.Fatal("replayed operation or missing recovery notice", start.Inputs, start.Conversation)
				}
				if data, err := os.ReadFile(filepath.Join(b.dir, "effects")); err != nil || string(data) != "ran\n" {
					t.Fatal("side effect count", err)
				}
			}
			if _, p := s.RuntimeTurnOutput(ctx, c, contract.TurnOutputRequest{Turn: start.Turn, Outcome: contract.TurnCompleted, Final: "recovered"}); p != nil {
				t.Fatal(p)
			}
			events, err := s.store.Events(ctx, room, 0, 256, nil)
			if err != nil {
				t.Fatal(err)
			}
			replies := 0
			for _, event := range events {
				if end, ok := event.Body.(contract.TurnEnded); ok && end.Session == sid {
					if end.Outcome != contract.TurnCompleted && len(end.Replies) != 0 {
						t.Fatal("premature failure reply", end)
					}
					replies += len(end.Replies)
				}
			}
			if replies != 1 {
				t.Fatalf("got %d replies, want one", replies)
			}
			if n := rows(t, s.store, "SELECT count(*) FROM deliveries WHERE to_id=? AND state IN ('pending','taken')", sid); n != 0 {
				t.Fatal("stale inputs", n)
			}
		})
	}
}
