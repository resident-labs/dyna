package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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

func TestDrainDoesNotTreatOtherModelTrafficAsBatchCompletion(t *testing.T) {
	d := NewDrain()
	link, agent := d.Worker(), d.Worker()
	started, release := make(chan struct{}), make(chan struct{})
	streamed := make(chan struct{})
	go func() {
		defer close(streamed)
		h := link.Model("turn", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-release }))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/model/v1/responses", nil))
	}()
	<-started
	if !agent.Start("agent") {
		t.Fatal("agent not admitted")
	}
	done := d.Begin()
	refuse := func(link *WorkerDrain, turn contract.TurnID) {
		t.Helper()
		w := httptest.NewRecorder()
		link.Model(turn, nil).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/responses", nil))
		if w.Header().Get(contract.ModelNotAdmittedHeader) != "draining" {
			t.Fatal("missing refusal receipt")
		}
	}
	refuse(link, "turn") // overlaps the earlier stream
	close(release)
	<-streamed
	refuse(link, "") // private handoff
	refuse(agent, "agent")
	if _, rounds, _ := d.Pending(); rounds != 1 {
		t.Fatalf("pending rounds: %d", rounds)
	}
	finish := link.Call()
	refuse(link, "turn")
	agent.CloseLink()
	link.CloseLink()
	select {
	case <-done:
		t.Fatal("lost in-flight tool on link close")
	default:
	}
	finish()
	select {
	case <-done:
	default:
		t.Fatal("leaked a hold after link close")
	}
}

func TestDrainCompletedProxyDoesNotHoldAnUnrelatedTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDrain()
		link := d.Worker()
		agent := d.Worker()
		if !agent.Start("agent") {
			t.Fatal("agent not admitted")
		}
		agent.ACPAgentStarted("agent")
		finish := link.Call()
		link.ProxyResponse("long-acp-turn")
		finish()
		another := d.Worker().Call()
		start := time.Now()
		done := d.Begin()
		another()
		<-done
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("grace lasted %v", elapsed)
		}
	})
}
