package live

import (
	"context"
	"errors"
	"testing"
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
	serve := func(ctx context.Context, in <-chan contract.BoxMessage) error { <-ctx.Done(); return ctx.Err() }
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
	first := session.AttachRuntime(parent, "one", "box-a", serve)
	session.SetChannel(NewChannel(func() {}))
	session.Channel().Close()
	session.SetChannel(NewChannel(func() {}))
	if got := session.AttachRuntime(parent, "one", "box-a", serve); got != first {
		t.Fatal("reconnected compute opened a second runtime link")
	}
	restarted := session.AttachRuntime(parent, "one", "box-b", serve)
	stopped(first)
	second := session.AttachRuntime(parent, "two", "box-b", serve)
	stopped(restarted)
	cancel()
	stopped(second)
	session.DetachRuntime()
	if session.Runtime() != nil {
		t.Fatal("retained dead runtime")
	}
}
