package websearch

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func searchStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	now := time.Now()
	engine := contract.Principal{Kind: contract.PrincipalEngine}
	start := contract.Event{ID: "start", Room: "room", Time: now, From: engine, Body: contract.SessionStarted{}}
	pending := contract.Event{ID: "box", Room: "room", Time: now, From: engine, Body: contract.BoxChanged{}}
	session := store.Session{ID: "worker", Room: "room", NewRoomName: "room", Name: "worker", Profile: "test", Box: "box"}
	if _, err := st.StartSession(t.Context(), session, "", contract.BoxSizeAgent, "", start, pending, "", false, "", "", 0); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestWebSearchUsesStoredKey(t *testing.T) {
	s := New(searchStore(t), time.Now, nil, nil)
	ctx := t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Subscription-Token") != "private-key" || r.URL.Query().Get("q") != "example" {
			t.Error("wrong request")
		}
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"Example","url":"https://example.org","description":"Result"}]}}`))
	}))
	defer server.Close()
	s.braveURL = server.URL
	if err := s.store.SetSearchKey(ctx, "brave", "private-key"); err != nil {
		t.Fatal(err)
	}
	response, problem := s.WebSearch(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: "worker"}, contract.WebSearchRequest{Query: "example"})
	if problem != nil || len(response.Results) != 1 || response.Results[0].URL != "https://example.org" {
		t.Fatalf("search: %+v %v", response, problem)
	}
	// A result's title and snippet are the page's text, so each names the web and the result's domain.
	if got := response.Results[0]; got.Title != "<outside source=\"web\" author=\"example.org\">\nExample\n</outside>" || got.Snippet != "<outside source=\"web\" author=\"example.org\">\nResult\n</outside>" {
		t.Fatalf("result: %+v", got)
	}
}

func TestSearchKeysAreOwnerOnly(t *testing.T) {
	s := New(searchStore(t), time.Now, nil, nil)
	ctx := t.Context()
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	session := contract.Principal{Kind: contract.PrincipalSession, Session: "worker"}
	req := contract.WebsearchSetKeyRequest{Provider: "muse", Key: "private-key"}
	if _, problem := s.WebsearchSetKey(ctx, session, req); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("session set: %v", problem)
	}
	if _, problem := s.WebsearchSetKey(ctx, owner, req); problem != nil {
		t.Fatal(problem)
	}
	got, err := s.store.SearchKey(ctx, "muse")
	if err != nil || got != req.Key {
		t.Fatalf("saved key: %v", err)
	}
	if _, problem := s.WebsearchRemoveKey(ctx, session, contract.WebsearchRemoveKeyRequest{Provider: "muse"}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("session remove: %v", problem)
	}
	if _, problem := s.WebsearchRemoveKey(ctx, owner, contract.WebsearchRemoveKeyRequest{Provider: "muse"}); problem != nil {
		t.Fatal(problem)
	}
	if _, err := s.store.SearchKey(ctx, "muse"); err == nil {
		t.Fatal("key remains")
	}
}
