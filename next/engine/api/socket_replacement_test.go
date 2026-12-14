package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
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

func TestStandingSocketGenerations(t *testing.T) {
	dir := t.TempDir()
	open := func() *Sockets {
		t.Helper()
		s := NewSockets(New(&fakeService{}, nil), dir, 0, nil)
		t.Cleanup(func() { _ = s.Close() })
		if err := s.AddSessionBox("b", "s", "r", true); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.RotateStandingBox("b", "s", "r"); err == nil {
		t.Fatal("rotated without fencing requests")
	}
	if err := s.AddBox("ordinary", "other", "r"); err != nil {
		t.Fatal(err)
	}
	ordinary := s.BoxGeneration("ordinary").entry.listener.Addr().String()
	if s.StandingPath("ordinary") != "" || ordinary != filepath.Join(dir, "boxes", "ordinary.sock") {
		t.Fatalf("ordinary endpoint changed: %s", ordinary)
	}
	seen := make(map[string]bool)
	for range 4 {
		path := s.StandingPath("b")
		if path == "" || seen[path] || len(path) >= 108 {
			t.Fatalf("invalid or reused socket path %q", path)
		}
		seen[path] = true
		old := s.BoxGeneration("b")
		finish, ok := s.FenceBox("b")
		if !ok {
			t.Fatal("idle box refused")
		}
		if err := s.RotateStandingBox("b", "s", "r"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("previous endpoint still present: %v", err)
		}
		fresh := s.BoxGeneration("b")
		if got := request(fresh.entry.server.Handler, "/", "").Code; got != http.StatusConflict {
			t.Fatalf("fresh listener admitted work before commit: %d", got)
		}
		finish(false)
		if got := request(old.entry.server.Handler, "/", "").Code; got != http.StatusConflict {
			t.Fatalf("stale handler reached new cycle: %d", got)
		}
		if got := request(fresh.entry.server.Handler, "/", "").Code; got != http.StatusNotFound {
			t.Fatalf("fresh listener remained fenced: %d", got)
		}
	}
	seen[s.StandingPath("b")] = true
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if path := open().StandingPath("b"); seen[path] {
		t.Fatalf("engine restart reused %q", path)
	}
}
