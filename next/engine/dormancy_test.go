package engine

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type dormantHost struct {
	fakeBoxes
	starts, stops     int
	removed           []contract.BoxID
	startErr, stopErr error
}

func (h *dormantHost) Start(context.Context, contract.BoxID) error { h.starts++; return h.startErr }
func (h *dormantHost) Remove(_ context.Context, id contract.BoxID) error {
	h.removed = append(h.removed, id)
	return nil
}
func (h *dormantHost) Stop(context.Context, contract.BoxID) error { h.stops++; return h.stopErr }

func quietSession(t *testing.T, jobs int) (*Service, *dormantHost, contract.RoomID, contract.SessionID, context.Context) {
	t.Helper()
	s, room, sid, ctx := setup(t)
	host := &dormantHost{}
	s.boxes = host
	resetLifecycle(s)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: sid}
	if _, err := s.BoxHello(ctx, caller, contract.BoxHelloRequest{}); err != nil {
		t.Fatal(err)
	}
	event, err := s.event(room, contract.Principal{Kind: contract.PrincipalEngine}, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.store.DispatchConversation(ctx, sid, "turn_quiet", event, false, false, store.ConversationPlan{})
	turn := d.Turn
	if err != nil {
		t.Fatal(err)
	}
	if _, problem := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnCompleted, ShellJobs: jobs}); problem != nil {
		t.Fatal(problem)
	}
	s.now = func() time.Time { return time.Unix(1000, 0).Add(11 * time.Minute) }
	return s, host, room, sid, ctx
}

func stateOf(t *testing.T, s *Service, ctx context.Context, sid contract.SessionID) contract.BoxState {
	t.Helper()
	session, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.store.Box(ctx, session.Box)
	if err != nil {
		t.Fatal(err)
	}
	return b.State
}

func wakeSession(t *testing.T, s *Service, ctx context.Context, room contract.RoomID, sid contract.SessionID) {
	t.Helper()
	_, problem := s.Post(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.PostRequest{Room: room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: sid}, Text: "wake"})
	if problem != nil {
		t.Fatal(problem)
	}
}

func TestDormancyStopsAndWakes(t *testing.T) {
	for _, agents := range []bool{true, false} {
		name := "agents on"
		if !agents {
			name = "agents off"
		}
		t.Run(name, func(t *testing.T) {
			s, h, room, sid, ctx := quietSession(t, 0)
			passLifecycle(t, s, ctx)
			if h.stops != 1 || stateOf(t, s, ctx, sid) != contract.BoxStopped {
				t.Fatal("quiet box did not stop")
			}
			owner := contract.Principal{Kind: contract.PrincipalOwner}
			if _, problem := s.HostSet(ctx, owner, contract.HostSetRequest{Host: "host", Agents: &agents}); problem != nil {
				t.Fatal(problem)
			}
			wakeSession(t, s, ctx, room, sid)
			passLifecycle(t, s, ctx)
			session, err := s.store.Session(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.store.Box(ctx, session.Box)
			if err != nil || h.starts != 1 || b.State != contract.BoxStarting || b.Host != "host" {
				t.Fatalf("woken box did not start on its host: %+v, starts=%d, err=%v", b, h.starts, err)
			}
		})
	}
}

func TestDormancyKeepsShellJobs(t *testing.T) {
	s, h, _, sid, ctx := quietSession(t, 1)
	passLifecycle(t, s, ctx)
	if h.stops != 0 || stateOf(t, s, ctx, sid) != contract.BoxReady {
		t.Fatal("box with shell jobs stopped")
	}
}

func TestStoppedBoxRejectsHello(t *testing.T) {
	s, _, _, sid, ctx := quietSession(t, 0)
	passLifecycle(t, s, ctx)
	_, problem := s.BoxHello(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: sid}, contract.BoxHelloRequest{})
	if problem == nil {
		t.Fatal("stopped box accepted hello")
	}
}
