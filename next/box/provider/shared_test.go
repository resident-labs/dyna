package provider

import (
	"context"
	"io"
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
		answer, err := ask(ctx, socket, operation, strings.Repeat(name, 64), boot)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := Dial(ctx, "/", answer)
		if err != nil {
			t.Fatalf("%s %s at %q: %v", operation, name, answer, err)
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
