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
	first := session.AttachRuntime(parent, "one", "box-a", "t1", serve)
	session.SetChannel(NewChannel(func() {}))
	session.Channel().Close()
	session.SetChannel(NewChannel(func() {}))
	if got := session.AttachRuntime(parent, "one", "box-a", "t1", serve); got != first {
		t.Fatal("reconnected compute opened a second runtime link")
	}
	restarted := session.AttachRuntime(parent, "one", "box-b", "t1", serve)
	stopped(first)
	second := session.AttachRuntime(parent, "two", "box-b", "t1", serve)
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
		link := session.AttachRuntime(t.Context(), "generation", "workspace", "old", serve)
		session.RuntimeSettled("old")
		session.AttachRuntime(t.Context(), "generation", "workspace", "next", serve)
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
