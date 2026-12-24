package provider

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// PiG conversations share a process. One that stops, or refuses to, leaves the others running, and when the process dies every
// conversation left in it resumes in its own HOME.
func TestConversationsInOneProcessEndAndResumeSeparately(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "control")
	storage, cgroup := testScratch(t), testCgroup(t)
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, socket, binary, "pig", cgroup, storage, "") }()
	defer func() { cancel(); <-done }()
	boot := probe(t, ctx, socket)

	type conversation struct {
		home, process string
		resuming      bool
		ended         <-chan struct{} // the engine lost its channel
	}
	open := func(operation, name, order string) conversation {
		t.Helper()
		var conn net.Conn
		for {
			answer, err := ask(ctx, socket, operation, strings.Repeat(name, 64), boot)
			if err != nil {
				t.Fatal(err)
			}
			if conn, err = Dial(ctx, "/", answer); err == nil {
				break
			}
			// Right after a crash the manager may still name the dead worker's link. The engine reconnects then too.
			if operation != "resume" || answer == ConversationLost || ctx.Err() != nil {
				t.Fatalf("%s %s at %q: %v", operation, name, answer, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Cleanup(func() { conn.Close() })
		got := make(chan conversation, 1)
		go ServeLink(ctx, conn, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/call" {
				io.WriteString(w, order)
				return
			}
			w.(http.Flusher).Flush()
			select {
			case got <- conversation{r.Header.Get("Home"), r.Header.Get("Process"), r.Header.Get("Resuming") == "true", r.Context().Done()}:
			default:
			}
			<-r.Context().Done()
		}))
		select {
		case c := <-got:
			return c
		case <-ctx.Done():
			t.Fatalf("%s did not open its channel", name)
			return conversation{}
		}
	}
	retire := func(name string) {
		t.Helper()
		if answer, err := ask(ctx, socket, "retire", strings.Repeat(name, 64), boot); err != nil || answer != Retired {
			t.Fatalf("retire %s: %q %v", name, answer, err)
		}
	}
	running := func(name string, c conversation) {
		t.Helper()
		select {
		case <-c.ended:
			t.Fatalf("%s lost its channel", name)
		case <-time.After(200 * time.Millisecond):
		}
	}

	a, b, c, hung := open("attach", "a", ""), open("attach", "b", ""), open("attach", "c", ""), open("attach", "d", "hang")
	if a.process != b.process || a.process != c.process || a.process != hung.process || a.home == b.home || a.resuming {
		t.Fatalf("not one process with separate folders: %+v %+v %+v %+v", a, b, c, hung)
	}
	retire("a")
	if _, err := os.Stat(a.home); !os.IsNotExist(err) {
		t.Errorf("the retired conversation's folder remains: %v", err)
	}
	retire("d")
	running("b", b)
	running("c", c)

	pid, err := strconv.Atoi(b.process)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-b.ended
	<-c.ended
	b2, c2 := open("resume", "b", ""), open("resume", "c", "")
	if b2.home != b.home || c2.home != c.home || !b2.resuming || !c2.resuming || b2.process == b.process || b2.process != c2.process {
		t.Fatalf("after the crash: %+v %+v, before: %+v %+v", b2, c2, b, c)
	}
	if fresh := open("attach", "e", ""); fresh.process != b2.process || fresh.resuming {
		t.Fatalf("a new conversation after the crash: %+v", fresh)
	}
}

// A stalled host can make a parking conversation close slowly. Its state is whole, so it must resume and not be given up.
func TestSlowlyClosingConversationKeepsItsHome(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "control")
	storage, cgroup := testScratch(t), testCgroup(t)
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, socket, binary, "pig", cgroup, storage, "") }()
	defer func() { cancel(); <-done }()
	boot, key := probe(t, ctx, socket), strings.Repeat("a", 64)

	type opened struct{ home, resuming string }
	channel := make(chan opened, 100)
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/call" {
			io.WriteString(w, "close slowly")
			return
		}
		w.(http.Flusher).Flush()
		channel <- opened{r.Header.Get("Home"), r.Header.Get("Resuming")}
		<-r.Context().Done()
	})
	answer, err := ask(ctx, socket, "attach", key, boot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := Dial(ctx, "/", answer)
	if err != nil {
		t.Fatal(err)
	}
	go ServeLink(ctx, conn, serve)
	first := <-channel
	conn.Close()
	time.Sleep(3 * time.Second) // it notices the lost link and starts to park
	for {
		answer, err := ask(ctx, socket, "resume", key, boot)
		if answer == ConversationLost || ctx.Err() != nil {
			t.Fatalf("resume after a slow close: %q %v", answer, err)
		}
		if conn, err := Dial(ctx, "/", answer); err == nil {
			defer conn.Close()
			go ServeLink(ctx, conn, serve)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case again := <-channel:
		if again.home != first.home || again.resuming != "true" {
			t.Fatalf("resumed %+v after %+v", again, first)
		}
	case <-ctx.Done():
		t.Fatal("the resumed conversation did not open its channel")
	}
}
