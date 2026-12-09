package engine

import (
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestASessionServedByAnotherAccountRecordsTheMove(t *testing.T) {
	s, room, session, ctx := setup(t)
	for _, account := range []struct{ id, proxy, label string }{{"acc-a", "claude-a.json", "Claude 1"}, {"acc-b", "claude-b.json", "Claude 2"}} {
		if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: account.proxy, Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
			t.Fatal(err)
		}
		if err := s.store.BindAccount(ctx, contract.AccountID(account.id), account.proxy, contract.ProviderAnthropic, account.label); err != nil {
			t.Fatal(err)
		}
	}
	affinity := string(session)
	// The first answer since the engine started only notes the account; the same account again is no move, and a worker keeps its own.
	s.AccountServed(ctx, room, session, affinity, "claude-a.json")
	s.AccountServed(ctx, room, session, affinity, "claude-a.json")
	s.AccountServed(ctx, room, session, affinity+"/w1", "claude-b.json")
	s.AccountServed(ctx, room, session, affinity, "claude-b.json")
	want := contract.SessionAccountChanged{Session: session, Account: "acc-b", Label: "Claude 2", Previous: "acc-a", PreviousLabel: "Claude 1"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := eventsOf[contract.SessionAccountChanged](t, s, ctx, room)
		if len(got) == 1 && got[0] == want {
			break
		}
		if len(got) > 1 || time.Now().After(deadline) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
