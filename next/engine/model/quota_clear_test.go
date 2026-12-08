package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestQuotaClearFencesInflightRead(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dyna/credentials" {
			_, _ = w.Write([]byte(`{"credentials":[{"id":"invented","auth_index":"index","provider":"claude","state":"unknown"}]}`))
			return
		}
		if r.URL.Path == "/v8/management/routing/status" {
			return
		}
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"files":[{"auth_index":"index","status_code":401}]}`))
	}))
	defer server.Close()
	q := (&Proxy{client: &http.Client{Transport: quotaTestTransport{server.URL, server.Client().Transport}}}).Quotas("key", quotaStore(t), time.Now)
	done := make(chan struct{})
	go func() { _, _ = q.Read(context.Background()); close(done) }()
	<-started
	q.Clear()
	close(release)
	<-done
	if q.ObservedState("index") != CredentialUnknown {
		t.Fatal("stale usage changed the new account state")
	}
}

func TestPassiveQuotaLeavesAccountStateUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"credentials":[{"id":"invented","auth_index":"index","provider":"kimi","state":"unknown"}]}`))
	}))
	defer server.Close()
	q := (&Proxy{client: &http.Client{Transport: quotaTestTransport{server.URL, server.Client().Transport}}}).Quotas("key", quotaStore(t), time.Now)
	if _, err := q.Read(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.CachedUsage("account"); !ok {
		t.Fatal("search cannot read passive usage")
	}
	if state := q.ObservedState("index"); state != CredentialUnknown {
		t.Fatalf("state = %s", state)
	}
}

func TestQuotaClearAccountEvictsOnlyTargetAndFencesInflightRead(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	for _, tc := range []struct {
		account contract.AccountID
		proxyID string
		label   string
	}{
		{"acc-a", "proxy-a", "A"},
		{"acc-b", "proxy-b", "B"},
	} {
		if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: tc.proxyID, Provider: "claude", Record: []byte("{}")}, true); err != nil {
			t.Fatal(err)
		}
		if err := st.BindAccount(ctx, tc.account, tc.proxyID, contract.ProviderAnthropic, tc.label); err != nil {
			t.Fatal(err)
		}
	}

	var callsA, callsB atomic.Int32
	var blockA atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dyna/credentials":
			_, _ = w.Write([]byte(`{"credentials":[{"id":"proxy-a","auth_index":"idx-a","provider":"claude","state":"unknown"},{"id":"proxy-b","auth_index":"idx-b","provider":"claude","state":"unknown"}]}`))
		case "/v8/management/routing/status":
			_, _ = w.Write([]byte(`{}`))
		case "/v0/management/auth-files/quota":
			idx := r.URL.Query().Get("auth_index")
			switch idx {
			case "idx-a":
				callsA.Add(1)
				if blockA.Load() {
					close(started)
					<-release
				}
				_, _ = w.Write([]byte(`{"files":[{"auth_index":"idx-a","status_code":200,"windows":[{"kind":"session","utilization":90}]}]}`))
			case "idx-b":
				callsB.Add(1)
				_, _ = w.Write([]byte(`{"files":[{"auth_index":"idx-b","status_code":200,"windows":[{"kind":"session","utilization":20}]}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	q := (&Proxy{client: &http.Client{Transport: quotaTestTransport{server.URL, server.Client().Transport}}}).Quotas("key", st, time.Now)
	if _, err := q.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Fatalf("initial calls = (%d, %d), want (1, 1)", callsA.Load(), callsB.Load())
	}

	q.ClearAccount("acc-a")
	if _, ok := q.CachedUsage("acc-a"); ok {
		t.Fatal("acc-a remained cached after ClearAccount")
	}
	if q.ObservedState("idx-a") != CredentialUnknown {
		t.Fatalf("idx-a observed state = %s, want unknown", q.ObservedState("idx-a"))
	}
	if _, ok := q.CachedUsage("acc-b"); !ok {
		t.Fatal("acc-b was evicted by ClearAccount(acc-a)")
	}
	if q.ObservedState("idx-b") != CredentialConnected {
		t.Fatalf("idx-b observed state = %s, want connected", q.ObservedState("idx-b"))
	}

	if _, err := q.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if callsA.Load() != 2 || callsB.Load() != 1 {
		t.Fatalf("after ClearAccount Read calls = (%d, %d), want (2, 1)", callsA.Load(), callsB.Load())
	}

	// An inflight read for acc-a fenced by ClearAccount("acc-a") must not repopulate acc-a's cache,
	// while acc-b's cached reading stays intact.
	q.ClearAccount("acc-a")
	blockA.Store(true)
	done := make(chan struct{})
	go func() { _, _ = q.Read(ctx); close(done) }()
	<-started
	q.ClearAccount("acc-a")
	close(release)
	<-done
	if _, ok := q.CachedUsage("acc-a"); ok {
		t.Fatal("fenced inflight read repopulated acc-a cache")
	}
	if _, ok := q.CachedUsage("acc-b"); !ok {
		t.Fatal("acc-b was evicted during inflight ClearAccount(acc-a)")
	}
}
