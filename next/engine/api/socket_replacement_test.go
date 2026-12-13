package api

import (
	"errors"
	"net/http"
	"testing"
)

func TestReplacementFencesRequestsOfEverySocketGeneration(t *testing.T) {
	sockets := NewSockets(New(&fakeService{}, nil), t.TempDir(), 0, nil)
	defer sockets.Close()
	add := func() *socket {
		t.Helper()
		if err := sockets.AddBox("b", "s", "r"); err != nil {
			t.Fatal(err)
		}
		return sockets.BoxGeneration("b").entry
	}
	first := add()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	slow := sockets.boxHandler("b", first, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-release }))
	go func() { request(slow, "/", ""); close(done) }()
	<-entered
	if err := sockets.RemoveBox("b"); err != nil {
		t.Fatal(err)
	}
	second := add()
	if _, ok := sockets.FenceBox("b"); ok {
		t.Fatal("handler from earlier generation was not joined")
	}
	close(release)
	<-done
	finish, ok := sockets.FenceBox("b")
	if !ok {
		t.Fatal("idle socket refused")
	}
	stale := func(entry *socket) {
		t.Helper()
		if got := request(entry.server.Handler, "/", "").Code; got != http.StatusConflict {
			t.Fatalf("stale RPC reached session: status %d", got)
		}
	}
	stale(first)
	stale(second)
	finish(false)
	if got := request(second.server.Handler, "/", "").Code; got != http.StatusNotFound {
		t.Fatalf("rollback left listener blocked: status %d", got)
	}
	finish, ok = sockets.FenceBox("b")
	if !ok {
		t.Fatal("retry refused")
	}
	finish(true)
	stale(first)
	stale(second)
	if sockets.BoxGeneration("b").entry != nil {
		t.Fatal("retired socket remained reachable")
	}
	if err := sockets.AddBox("b", "s", "r"); !errors.Is(err, ErrBoxRetired) {
		t.Fatalf("startup snapshot reopened old listener: %v", err)
	}
}
