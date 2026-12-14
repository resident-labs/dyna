package websearch

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestWebSearchFallsBackWithinTheRoom(t *testing.T) {
	ctx := t.Context()
	st := searchStore(t)
	for id, provider := range map[contract.AccountID]contract.AccountProvider{
		"inactive": contract.ProviderAnthropic, "unknown": contract.ProviderKimi, "spent": contract.ProviderOpenAI,
		"other": contract.ProviderZAI, "available": contract.ProviderZAI,
	} {
		auth := store.ProxyAuth{ID: "proxy-" + string(id), Provider: string(provider), Record: []byte("{}")}
		if err := st.SaveProxyAuth(ctx, auth, true); err != nil {
			t.Fatal(err)
		}
		if err := st.BindAccount(ctx, id, auth.ID, provider, string(id)); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Activate(t, st, contract.ProviderKimi, "unknown")
	storetest.Activate(t, st, contract.ProviderOpenAI, "spent")
	storetest.Activate(t, st, contract.ProviderZAI, "available")
	if err := st.CreateRoom(ctx, "other", "other", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAccountRooms(ctx, "other", []contract.RoomID{"other"}, nil); err != nil {
		t.Fatal(err)
	}
	usage := map[contract.AccountID]contract.AccountUsage{
		"inactive":  {Windows: []contract.UsageWindow{{UsedPercent: 0}}},
		"spent":     {Windows: []contract.UsageWindow{{UsedPercent: 100}}},
		"available": {Windows: []contract.UsageWindow{{UsedPercent: 20}}},
	}
	cached := func(id contract.AccountID) (contract.AccountUsage, bool) {
		u, ok := usage[id]
		return u, ok
	}
	var calls []string
	client := func(ids []string) *http.Client {
		return &http.Client{Transport: searchTransport(func(*http.Request) (*http.Response, error) {
			calls = append(calls, ids...)
			if slices.Contains(ids, "proxy-available") {
				return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"results":[]}`))}, nil
		})}
	}
	now := time.Now()
	s := New(st, func() time.Time { return now }, client, cached)
	worker := contract.Principal{Kind: contract.PrincipalSession, Session: "worker"}
	check := func(caller contract.Principal, reason contract.WebSearchAttemptReason, want ...string) {
		t.Helper()
		calls = nil
		got, problem := s.WebSearch(ctx, caller, contract.WebSearchRequest{Query: "example"})
		if problem != nil || got.Provider != "kimi" || !slices.Equal(calls, want) {
			t.Fatalf("calls %v, want %v; search: %+v %v", calls, want, got, problem)
		}
		spent := contract.WebSearchAttempt{Provider: "chatgpt", Reason: contract.WebSearchNoQuota}
		failed := slices.ContainsFunc(got.Attempts, func(a contract.WebSearchAttempt) bool {
			return a.Provider == "zai" && a.Reason == reason
		})
		if !slices.Contains(got.Attempts, spent) || !failed {
			t.Fatalf("attempts: %+v", got.Attempts)
		}
	}
	// Known headroom ranks ahead of an unknown quota, except after a recent failure in this room.
	check(worker, contract.WebSearchFailed, "proxy-available", "proxy-unknown")
	check(worker, contract.WebSearchRecentFailure, "proxy-unknown")
	check(contract.Principal{Kind: contract.PrincipalOwner}, contract.WebSearchFailed, "proxy-available", "proxy-unknown")
	now = now.Add(5 * time.Minute)
	check(worker, contract.WebSearchFailed, "proxy-available", "proxy-unknown")
}
