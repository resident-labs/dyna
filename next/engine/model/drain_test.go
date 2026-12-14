package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestDrainWaitsForCallsAndLeavesNewCallsUnsent(t *testing.T) {
	d := NewDrain()
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h := d.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-release }))
	go func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil)); close(finished) }()
	<-entered
	zero := d.Begin()
	select {
	case <-zero:
		t.Fatal("drained before call finished")
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	blocked := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil).WithContext(ctx))
		close(blocked)
	}()
	cancel()
	<-blocked
	select {
	case <-zero:
		t.Fatal("drained before call finished")
	default:
	}
	close(release)
	<-finished
	<-zero
}

func TestConversationDrainOnlyAcknowledgesUnsentCalls(t *testing.T) {
	d := NewDrain()
	entered, release := make(chan struct{}), make(chan struct{})
	up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		// An upstream 503 must never look like an engine refusal.
		w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
		w.Header().Set(contract.ModelDeliveryHeader, "upstream")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()
	releaseProxy := sync.OnceFunc(func() { close(release) })
	defer releaseProxy()
	h := d.Conversation(Handler(up.Listener.Addr().String(), "key", "session", []string{"a"}, Static([]string{"one"}, "", nil)))
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/responses", strings.NewReader(`{"model":"a"}`)))
		return w
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- request() }()
	select {
	case <-entered:
	case w := <-first:
		t.Fatalf("model call never reached proxy: %d", w.Code)
	}
	done := d.Begin()
	if w := request(); w.Code != http.StatusServiceUnavailable || w.Header().Get(contract.ModelNotAdmittedHeader) != "draining" {
		t.Fatalf("missing drain receipt: %d %v", w.Code, w.Header())
	}
	select {
	case <-done:
		t.Fatal("engine left while admitted model call was outstanding")
	default:
	}
	releaseProxy()
	if w := <-first; w.Code != http.StatusServiceUnavailable || w.Header().Get(contract.ModelNotAdmittedHeader) != "" || w.Header().Get(contract.ModelDeliveryHeader) != "" {
		t.Fatalf("proxy produced a false drain receipt: %d %v", w.Code, w.Header())
	}
	<-done
}
