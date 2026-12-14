package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the real process manager launch an isolated worker, without a
// container runtime or a provider. A channel reconnect repeats only the GET.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "crashing-worker" {
		// Stand in for a CLI spawned into its own process group. The test
		// owns the connection and closes it to release cat after the checks.
		conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: os.Args[2], Net: "unix"})
		if err != nil {
			os.Exit(1)
		}
		file, err := conn.File()
		if err != nil {
			os.Exit(1)
		}
		child := exec.Command("timeout", "10", "cat")
		child.Stdin, child.Stdout = file, file
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if child.Start() != nil {
			os.Exit(1)
		}
		os.Exit(2)
	}
	if len(os.Args) != 2 || os.Args[1] != "provider-worker" {
		os.Exit(m.Run())
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	err := Worker(ctx, func(ctx context.Context, client *http.Client) error {
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		home := os.Getenv("HOME")
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 0 || filepath.Dir(dir) != home || os.Getenv("TEST_KEY") != "" {
			return errors.New("private worker paths or environment violated")
		}
		resp, err := client.Post("http://dyna/call", "text/plain", strings.NewReader(home))
		if err != nil {
			return err
		}
		resp.Body.Close()
		for {
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://dyna/channel", nil)
			req.Header.Set("Home", home)
			req.Header.Set("Proxy", Proxy(ctx))
			req.Header.Set("Adapter", string(Adapter(ctx)))
			resp, err = client.Do(req)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				return nil
			}
		}
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWorkerSurvivesReconnectAndRetiresWithoutReplaying(t *testing.T) {
	for _, adapter := range []string{"pig", "agy", "vibe"} {
		t.Run(adapter, func(t *testing.T) { testReconnect(t, adapter) })
	}
}

func testReconnect(t *testing.T, adapter string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_KEY", "not for a conversation")
	t.Setenv("DYNA_PROVIDER_PROXY", "must not inherit")
	t.Setenv("DYNA_PROVIDER_ADAPTER", "must not inherit")
	socket := filepath.Join(t.TempDir(), "control")
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, socket, binary, adapter, Full) }()
	defer func() { cancel(); <-done }()
	boot := probe(t, ctx, socket)
	calls := make(chan string, 10)
	type connection struct {
		home  string
		proxy string
		close func()
	}
	attach := func(key string) connection {
		t.Helper()
		server, client := net.Pipe()
		go func() { defer client.Close(); _ = link(ctx, socket, request{"attach", key, boot}, client, client) }()
		var reply [1]byte
		if _, err := io.ReadFull(server, reply[:]); err != nil || string(reply[:]) != LinkReady {
			t.Fatalf("attach preamble %q: %v", reply, err)
		}
		got := make(chan connection, 1)
		go ServeLink(ctx, server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/call":
				data, _ := io.ReadAll(r.Body)
				calls <- string(data)
			case "/channel":
				if r.Header.Get("Adapter") != adapter {
					t.Error("worker adapter differs from manager")
				}
				got <- connection{r.Header.Get("Home"), r.Header.Get("Proxy"), func() { server.Close() }}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		}))
		select {
		case c := <-got:
			return c
		case <-ctx.Done():
			t.Fatal("worker did not open channel")
			return connection{}
		}
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	a := attach(first)
	b := attach(second)
	defer b.close()
	if a.proxy != b.proxy || adapter == "pig" && a.proxy != "" || adapter != "pig" && !strings.HasPrefix(a.proxy, "127.0.0.1:") {
		t.Fatalf("unexpected %s exit: %q %q", adapter, a.proxy, b.proxy)
	}
	if a.home == "" || a.home == b.home || <-calls != a.home || <-calls != b.home {
		t.Fatal("workers did not get independent homes")
	}
	a.close()
	again := attach(first)
	defer again.close()
	if again.home != a.home || len(calls) != 0 {
		t.Fatal("reconnect replaced worker or repeated a call")
	}
	// After a restart the background reaper and the next bind can ask
	// concurrently. Both must join the same exit; a later retry is final too.
	retire := func() error { return link(ctx, socket, request{"retire", first, boot}, nil, nil) }
	reaped := make(chan error, 1)
	go func() { reaped <- retire() }()
	if err := errors.Join(retire(), <-reaped, retire()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.home); !os.IsNotExist(err) {
		t.Errorf("retired native state remains: %v", err)
	}
	var reply strings.Builder
	if err := link(ctx, socket, request{"attach", first, boot}, nil, &reply); err != nil || reply.String() != ConversationLost {
		t.Fatalf("retired generation reopened: %v", err)
	}
	reply.Reset()
	if err := link(ctx, socket, request{"attach", second, "other-boot"}, nil, &reply); err != nil || reply.String() != RuntimeLost {
		t.Fatalf("new boot accepted a stale worker: %v", err)
	}
	if _, err := os.Stat(b.home); err != nil {
		t.Fatal("retiring A removed B")
	}
	if err := link(ctx, socket, request{"retire", second, boot}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestControlRejectsUnrecognizedRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(t.TempDir(), "control")
	go supervise(ctx, socket, "/missing", "pig", Full)
	boot := probe(t, ctx, socket)
	for _, req := range []request{{"attach", "..", boot}, {"unknown", strings.Repeat("a", 64), boot}, {"attach", strings.Repeat("c", 64), boot}} {
		c, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		json.NewEncoder(c).Encode(req)
		data, err := io.ReadAll(c)
		c.Close()
		if err != nil || len(data) > 0 {
			t.Fatalf("request %v: output=%s err=%v", req, data, err)
		}
	}
}

func TestAgyReadinessRequiresPinnedBinary(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("fake token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkAgy(token, token); fmt.Sprint(err) != "unsupported agy program" {
		t.Fatalf("unsupported binary: %v", err)
	}
	if err := checkAgy(token, token+"-missing"); fmt.Sprint(err) != "missing or invalid agy sign-in" {
		t.Fatalf("missing token: %v", err)
	}
}

func TestRetireStaysUnconfirmedWhenNativeChildOutlivesWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	dir := t.TempDir()
	// Short names also fit a long Go test temporary-directory prefix.
	childSocket := filepath.Join(dir, "c")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: childSocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	listener.SetDeadline(time.Now().Add(8 * time.Second))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(dir, "worker")
	if err := os.WriteFile(launcher, []byte(fmt.Sprintf("#!/bin/sh\nexec %q crashing-worker %q\n", binary, childSocket)), 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, socket, launcher, "pig", Full) }()
	defer func() { cancel(); <-done }()
	boot := probe(t, ctx, socket)
	key := strings.Repeat("d", 64)
	_ = link(ctx, socket, request{"attach", key, boot}, strings.NewReader(""), io.Discard)
	child, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	child.SetDeadline(time.Now().Add(5 * time.Second))
	for attempt := range 3 {
		// The first echo proves the native child has started before retire.
		if attempt != 0 && link(ctx, socket, request{"retire", key, boot}, nil, nil) == nil {
			t.Fatal("retirement confirmed after worker crash")
		}
		if _, err := child.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		var response [1]byte
		if _, err := io.ReadFull(child, response[:]); err != nil || response[0] != 'x' {
			t.Fatalf("native process did not survive: %v", err)
		}
	}
	var status strings.Builder
	if err := link(ctx, socket, request{"resume", key, boot}, nil, &status); err != nil || status.String() != Unconfirmed {
		t.Fatalf("strict resume after worker crash: %q %v", status.String(), err)
	}
}

func probe(t *testing.T, ctx context.Context, socket string) string {
	t.Helper()
	var boot strings.Builder
	if err := link(ctx, socket, request{Operation: "probe"}, nil, &boot); err != nil {
		t.Fatal(err)
	}
	return boot.String()
}
