package live

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestRuntimeLinkFollowsSessionNotChannel(t *testing.T) {
	session, _ := New(nil).CreateSession("s")
	if !session.Lock() {
		t.Fatal("no session")
	}
	defer session.Unlock()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	serve := func(ctx context.Context, in <-chan contract.BoxMessage, _ <-chan struct{}) error {
		<-ctx.Done()
		return ctx.Err()
	}
	stopped := func(link *RuntimeLink) {
		t.Helper()
		select {
		case <-link.Done:
			if !errors.Is(link.Err, context.Canceled) {
				t.Fatal(link.Err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("provider link outlived its owner")
		}
	}
	first := session.AttachRuntime(parent, 1, "one", "box-a", "t1", serve)
	session.SetChannel(NewChannel(func() {}))
	session.Channel().Close()
	session.SetChannel(NewChannel(func() {}))
	if got := session.AttachRuntime(parent, 1, "one", "box-a", "t1", serve); got != first {
		t.Fatal("reconnected compute opened a second runtime link")
	}
	restarted := session.AttachRuntime(parent, 1, "one", "box-b", "t1", serve)
	stopped(first)
	second := session.AttachRuntime(parent, 1, "two", "box-b", "t1", serve)
	stopped(restarted)
	cancel()
	stopped(second)
	session.DetachRuntime()
	if session.Runtime() != nil {
		t.Fatal("retained dead runtime")
	}
}

func TestOnlyTheSettledTurnCanReleaseTheLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, _ := New(nil).CreateSession("s")
		serve := func(ctx context.Context, _ <-chan contract.BoxMessage, _ <-chan struct{}) error {
			<-ctx.Done()
			return ctx.Err()
		}
		session.Lock()
		link := session.AttachRuntime(t.Context(), 1, "generation", "workspace", "old", serve)
		session.RuntimeSettled("old")
		session.AttachRuntime(t.Context(), 1, "generation", "workspace", "next", serve)
		session.RuntimeSettled("old")
		session.Unlock()
		time.Sleep(handoffWindow + time.Second)
		session.Lock()
		if session.Runtime() != link {
			t.Fatal("old turn released an active worker")
		}
		session.RuntimeSettled("next")
		session.Unlock()
		time.Sleep(handoffWindow + time.Second)
		synctest.Wait()
		select {
		case <-link.Done:
		default:
			t.Fatal("idle link kept provider slot")
		}
	})
}

func TestPressureYieldsOnlySettledLinksOfTheFullActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := func(id contract.SessionID, activation int64, settled bool) (*Session, *RuntimeLink) {
			s, _ := l.CreateSession(id)
			s.Lock()
			defer s.Unlock()
			link := s.AttachRuntime(ctx, activation, "gen", "workspace", "turn", func(ctx context.Context, _ <-chan contract.BoxMessage, _ <-chan struct{}) error {
				<-ctx.Done()
				return ctx.Err()
			})
			if settled {
				s.RuntimeSettled("turn")
			}
			return s, link
		}
		_, active := start("active", 1, false)
		_, other := start("other", 2, true)
		s, handoff := start("handoff", 1, true)
		s.ProtectHandoff(handoff, time.Now().Add(contract.HandoffTimeout))
		early, requested := start("early", 1, false)
		early.ProtectHandoff(requested, time.Now().Add(contract.HandoffTimeout))
		early.Lock()
		early.RuntimeSettled("turn")
		early.Unlock()
		busy, compact := start("compact", 1, true)
		busy.Lock()
		busy.SetChannel(NewChannel(func() {}))
		busy.Channel().AskCompact("turn", time.Now().Add(time.Minute), time.Now())
		busy.Unlock()
		_, idle := start("idle", 1, true)
		l.YieldIdleRuntime(1)
		time.Sleep(15 * time.Second)
		synctest.Wait()
		select {
		case <-idle.Done:
			t.Fatal("lost the response grace")
		default:
		}
		if !l.YieldIdleRuntime(1) || l.YieldIdleRuntime(1) {
			t.Fatal("expected exactly one eligible link")
		}
		synctest.Wait()
		select {
		case <-idle.Done:
		default:
			t.Fatal("idle session still connected")
		}
		for _, link := range []*RuntimeLink{active, other, handoff, requested, compact} {
			select {
			case <-link.Done:
				t.Fatal("disconnected protected session")
			default:
			}
		}
		time.Sleep(contract.HandoffTimeout)
		for range 2 {
			if !l.YieldIdleRuntime(1) {
				t.Fatal("expired protection still held a link")
			}
		}
		if l.YieldIdleRuntime(1) {
			t.Fatal("yielded more than the two expired handoffs")
		}
		synctest.Wait()
		for _, link := range []*RuntimeLink{handoff, requested} {
			select {
			case <-link.Done:
			default:
				t.Fatal("expired handoff still connected")
			}
		}
	})
}
