package engine

import (
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestASessionServedByAnotherAccountRecordsTheMove(t *testing.T) {
	s, room, session, ctx := setup(t)
	for _, account := range []struct {
		id, proxy, label string
		provider         contract.AccountProvider
	}{{"acc-a", "claude-a.json", "Claude 1", contract.ProviderAnthropic}, {"acc-b", "claude-b.json", "Claude 2", contract.ProviderAnthropic}, {"acc-c", "codex-c.json", "ChatGPT 1", contract.ProviderOpenAI}} {
		if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: account.proxy, Provider: string(account.provider), Record: []byte(`{}`)}, true); err != nil {
			t.Fatal(err)
		}
		if err := s.store.BindAccount(ctx, contract.AccountID(account.id), account.proxy, account.provider, account.label); err != nil {
			t.Fatal(err)
		}
	}
	affinity := string(session)
	// The first answer since the engine started only notes the account; the same account again is no move, a worker keeps its
	// own, and another provider, as root's advisor calls, keeps its own chain.
	for _, proxy := range []string{"claude-a.json", "codex-c.json", "claude-a.json", "codex-c.json", "claude-a.json"} {
		s.AccountServed(ctx, room, session, affinity, proxy)
	}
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
	// A closed session's chains, its workers' too, are forgotten.
	s.SessionClosed(session)
	s.servedMu.Lock()
	left := len(s.served)
	s.servedMu.Unlock()
	if left != 0 {
		t.Fatalf("%d chains left after the close", left)
	}
}
