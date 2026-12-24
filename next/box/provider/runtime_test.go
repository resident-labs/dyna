package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
		home := Home(ctx)
		if os.Getenv("DYNA_PROVIDER_SHARED") == "1" {
			if dir == home || dir != os.Getenv("HOME") {
				return errors.New("shared process works in a conversation's folder")
			}
			dir = filepath.Join(home, "cwd")
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 0 || filepath.Dir(dir) != home || os.Getenv("TEST_KEY") != "" {
			return errors.New("private worker paths or environment violated")
		}
		resp, err := client.Post("http://dyna/call", "text/plain", strings.NewReader(home))
		if err != nil {
			return err
		}
		order, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(order) == "hang" {
			// A conversation that ignores its stop, as after a deadlock.
			ctx = context.WithoutCancel(ctx)
		}
		if string(order) == "close slowly" {
			SetIdleCheck(ctx, 50*time.Millisecond, func() bool { return true })
			defer time.Sleep(11 * time.Second)
		}
		for {
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://dyna/channel", nil)
			req.Header.Set("Home", home)
			req.Header.Set("Proxy", Proxy(ctx))
			req.Header.Set("Adapter", string(Adapter(ctx)))
			req.Header.Set("Process", strconv.Itoa(os.Getpid()))
			req.Header.Set("Resuming", strconv.FormatBool(Resuming(ctx)))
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
	storage := testScratch(t)
	cgroup := testCgroup(t)
	go func() { done <- supervise(ctx, socket, binary, adapter, cgroup, storage, "") }()
	defer func() { cancel(); <-done }()
	boot := probe(t, ctx, socket)
	calls := make(chan string, 10)
	type connection struct {
		home  string
		proxy string
		close func()
	}
	attach := func(key string, server net.Conn) connection {
		t.Helper()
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
	open := func(key string) net.Conn {
		t.Helper()
		answer, err := ask(ctx, socket, "attach", key, boot)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := Dial(ctx, "/", answer)
		if err != nil {
			t.Fatalf("worker at %q: %v", answer, err)
		}
		return conn
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	a := attach(first, open(first))
	b := attach(second, open(second))
	defer b.close()
	if a.proxy != b.proxy || adapter == "pig" && a.proxy != "" || adapter != "pig" && !strings.HasPrefix(a.proxy, "127.0.0.1:") {
		t.Fatalf("unexpected %s exit: %q %q", adapter, a.proxy, b.proxy)
	}
	if filepath.Dir(a.home) != storage.dir || filepath.Dir(b.home) != storage.dir || a.home == b.home || <-calls != a.home || <-calls != b.home {
		t.Fatal("workers did not get independent homes")
	}
	// Pressure must reach the host before any worker starts, but must
	// not prevent reconnecting or retiring the workers already running.
	file, data, pressure := "pids.current", "900", TaskPressure
	if adapter == "pig" {
		file, data, pressure = "memory.stat", "anon 1800000000\nshmem 0\n", MemoryPressure
	}
	if err := os.WriteFile(filepath.Join(cgroup, file), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if answer, err := ask(ctx, socket, "attach", strings.Repeat("c", 64), boot); err != nil || answer != pressure {
		t.Fatalf("pressure response %q: %v", answer, err)
	}
	a.close()
	// An older engine, as after a rollback, reaches the same worker through its command in the container.
	server, client := net.Pipe()
	go func() { defer client.Close(); _ = link(ctx, socket, request{"attach", first, boot}, client, client) }()
	var preamble [1]byte
	if _, err := io.ReadFull(server, preamble[:]); err != nil || string(preamble[:]) != LinkReady {
		t.Fatalf("attach preamble %q: %v", preamble, err)
	}
	again := attach(first, server)
	defer again.close()
	if again.home != a.home || len(calls) != 0 {
		t.Fatal("reconnect replaced worker or repeated a call")
	}
	// After a restart the background reaper and the next bind can ask
	// concurrently. Both must join the same exit; a later retry is final too.
	retire := func(key string) error {
		if answer, err := ask(ctx, socket, "retire", key, boot); err != nil || answer != Retired {
			return fmt.Errorf("retirement answer %q: %w", answer, err)
		}
		return nil
	}
	reaped := make(chan error, 1)
	go func() { reaped <- retire(first) }()
	if err := errors.Join(retire(first), <-reaped, retire(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.home); !os.IsNotExist(err) {
		t.Errorf("retired native state remains: %v", err)
	}
	if answer, err := ask(ctx, socket, "attach", first, boot); err != nil || answer != ConversationLost {
		t.Fatalf("retired generation reopened: %q %v", answer, err)
	}
	if answer, err := ask(ctx, socket, "attach", second, "other-boot"); err != nil || answer != RuntimeLost {
		t.Fatalf("new boot accepted a stale worker: %q %v", answer, err)
	}
	if _, err := os.Stat(b.home); err != nil {
		t.Fatal("retiring A removed B")
	}
	if err := retire(second); err != nil {
		t.Fatal(err)
	}
}

func TestControlRejectsUnrecognizedRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(t.TempDir(), "control")
	go supervise(ctx, socket, "/missing", "pig", testCgroup(t), testScratch(t), "")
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

func TestRetireConfirmsAfterWorkerCrash(t *testing.T) {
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
	storage := testScratch(t)
	cgroup := testCgroup(t)
	go func() { done <- supervise(ctx, socket, launcher, "agy", cgroup, storage, "") }()
	defer func() { cancel(); <-done }()
	boot := probe(t, ctx, socket)
	key := strings.Repeat("d", 64)
	if _, err := ask(ctx, socket, "attach", key, boot); err != nil {
		t.Fatal(err)
	}
	child, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	child.SetDeadline(time.Now().Add(5 * time.Second))
	// The echo proves the native child started before the worker crashed.
	if _, err := child.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var response [1]byte
	if _, err := io.ReadFull(child, response[:]); err != nil || response[0] != 'x' {
		t.Fatalf("native process did not start: %v", err)
	}
	if answer, err := ask(ctx, socket, "retire", key, boot); err != nil || answer != Retired {
		t.Fatalf("retirement refused after worker crash: %q %v", answer, err)
	}
	if answer, err := ask(ctx, socket, "resume", key, boot); err != nil || answer != ConversationLost {
		t.Fatalf("strict resume after retirement: %q %v", answer, err)
	}
}

// ask is the engine's side of one request, to a manager outside any container.
func ask(ctx context.Context, socket, operation, key, boot string) (string, error) {
	manager, err := Dial(ctx, "/", socket)
	if err != nil {
		return "", err
	}
	return Ask(ctx, manager, operation, key, boot)
}

// The command an older engine runs in the container waits for the manager to start.
func probe(t *testing.T, ctx context.Context, socket string) string {
	t.Helper()
	var boot strings.Builder
	if err := link(ctx, socket, request{Operation: "probe"}, nil, &boot); err != nil {
		t.Fatal(err)
	}
	return boot.String()
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestUncleanWorkerExitResumesSameHomeAndLogsCause(t *testing.T) {
	for _, tc := range []struct {
		name, crash, wantLog string
	}{
		{"exit", "exit 13", "exit=13"},
		{"signal", "kill -9 $$", "signal=killed (9)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var logs syncBuffer
			prevOut := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(prevOut)

			dir := t.TempDir()
			binary := filepath.Join(dir, "worker")
			script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${DYNA_RESUME:-}" = 1 ]; then
 [ "$(cat "$HOME/native")" = alive ] || exit 1
 echo resumed > "$HOME/native"
 exit 78
fi
echo alive > "$HOME/native"
echo "cli died mid-turn" >&2
%s
`, tc.crash)
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			m := manager{cgroup: testCgroup(t), ctx: ctx, scratch: testScratch(t), binary: binary, adapter: "agy", slots: make(chan struct{}, 2), workers: make(map[string]*worker)}
			key := strings.Repeat("e", 64)
			firstLink := m.attach(key, false, false)
			w1 := m.workers[key]
			if w1 == nil || firstLink != filepath.Join(w1.home, "link") {
				t.Fatalf("first attach: %q", firstLink)
			}
			<-w1.done
			if w1.clean || w1.parked || w1.lost {
				t.Fatalf("unclean exit state: clean=%v parked=%v lost=%v", w1.clean, w1.parked, w1.lost)
			}
			// Simulate a stale link file left behind before resume to prove startWorker unlinks it.
			if err := os.WriteFile(firstLink, nil, 0600); err != nil {
				t.Fatal(err)
			}
			resumedLink := m.attach(key, true, false)
			if resumedLink != firstLink {
				t.Fatalf("resume attach = %q, want %q", resumedLink, firstLink)
			}
			w2 := m.workers[key]
			<-w2.done
			if w2 == w1 || !w2.parked {
				t.Fatalf("resumed worker did not park cleanly: parked=%v clean=%v", w2.parked, w2.clean)
			}
			data, err := os.ReadFile(filepath.Join(w1.home, "native"))
			if err != nil || string(data) != "resumed\n" {
				t.Fatalf("native state after resume: %q %v", data, err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for !strings.Contains(logs.String(), tc.wantLog) || !strings.Contains(logs.String(), "cli died mid-turn") {
				if time.Now().After(deadline) {
					t.Fatalf("logs missing %q or worker stderr: %s", tc.wantLog, logs.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			// A clean exit 0 (ErrStateLost) removes HOME and marks the conversation lost.
			cleanBin := filepath.Join(dir, "clean-worker")
			if err := os.WriteFile(cleanBin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			m.binary = cleanBin
			cleanKey := strings.Repeat("f", 64)
			_ = m.attach(cleanKey, false, false)
			<-m.workers[cleanKey].done
			if got := m.attach(cleanKey, true, false); got != ConversationLost {
				t.Fatalf("clean exit 0 resume = %q, want %q", got, ConversationLost)
			}
		})
	}
}

func TestWorkerCapacityByAdapter(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for adapter, workers := range map[string]int{"pig": 24, "agy": 32, "vibe": 16} {
		t.Run(adapter, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			socket := filepath.Join(t.TempDir(), "control")
			storage := testScratch(t)
			done := make(chan error, 1)
			cgroup := testCgroup(t)
			go func() { done <- supervise(ctx, socket, binary, adapter, cgroup, storage, "") }()
			defer func() { cancel(); <-done }()
			boot := probe(t, ctx, socket)
			ask := func(op string, i int) string {
				t.Helper()
				answer, err := ask(ctx, socket, op, fmt.Sprintf("%064x", i), boot)
				if err != nil {
					t.Fatal(err)
				}
				return answer
			}
			for i := range workers {
				if got := ask("attach", i); !filepath.IsAbs(got) {
					t.Fatalf("worker %d: %q", i+1, got)
				}
			}
			if adapter != "pig" && ask("attach", workers) != AtCapacity {
				t.Fatalf("admitted more than %d workers", workers)
			}
			for i := range workers {
				if got := ask("reattach", i); !filepath.IsAbs(got) {
					t.Fatalf("worker %d no longer live: %q", i+1, got)
				}
			}
		})
	}
}
