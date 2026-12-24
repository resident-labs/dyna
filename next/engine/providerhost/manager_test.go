package providerhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/resident-labs/dyna/box/provider"
)

// fakeManager answers for every container of the podman fixture. They all
// report the test process as their init, so it listens under that process's
// root in a /proc of the test's own. Its faults are files, like Podman's.
type fakeManager struct {
	data, root string

	mu      sync.Mutex
	workers int
	retired map[string]bool
}

func startFakeManager(t *testing.T, data string) {
	t.Helper()
	// Unix sockets have a fixed path budget, including the test name.
	dir, err := os.MkdirTemp("", "proc-")
	if err != nil {
		t.Fatal(err)
	}
	real := procDir
	procDir = dir
	m := &fakeManager{data: data, root: containerRoot(os.Getpid()), retired: make(map[string]bool)}
	if err := os.MkdirAll(filepath.Join(m.root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(m.root, provider.Control))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		listener.Close()
		procDir = real
		os.RemoveAll(dir)
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go m.answer(conn)
		}
	}()
}

func (m *fakeManager) fault(name string) bool {
	_, err := os.Stat(filepath.Join(m.data, name))
	return err == nil
}

func (m *fakeManager) answer(conn net.Conn) {
	defer conn.Close()
	var req struct{ Operation, Key, Boot string }
	if json.NewDecoder(conn).Decode(&req) != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	log, err := os.OpenFile(filepath.Join(m.data, "log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer log.Close()
	fmt.Fprintln(log, "manager", req.Operation)
	if m.fault("failed-" + req.Operation) {
		return
	}
	boot := "fixture-runtime-boot"
	if m.fault("rebooted") {
		boot = "replacement-boot-id"
	}
	var answer string
	if status, err := os.ReadFile(filepath.Join(m.data, "status")); req.Operation == "probe" {
		for fault, effect := range map[string]string{"changed-process": "process-incarnation", "changed-capture": "missing-capture", "busy-after-probe": "busy-capture"} {
			if m.fault(fault) {
				os.WriteFile(filepath.Join(m.data, effect), []byte("new"), 0600)
			}
		}
		if m.fault("receipt-failure") {
			os.WriteFile(os.Getenv("FAKE_RECEIPT_BLOCK"), nil, 0600)
		}
		answer = boot
		if m.fault("malformed-boot") {
			answer = "PRIVATE SENTINEL"
		}
	} else if err == nil {
		answer = string(status)
	} else if req.Boot != boot {
		answer = provider.RuntimeLost
	} else if req.Operation == "retire" {
		m.retired[req.Key] = true
		answer = provider.Retired
	} else if m.retired[req.Key] {
		answer = provider.ConversationLost
	} else {
		m.workers++
		answer = fmt.Sprintf("/tmp/worker-%d", m.workers)
		listener, err := net.Listen("unix", filepath.Join(m.root, answer))
		if err != nil {
			return
		}
		go fakeWorker(listener, req.Key)
	}
	json.NewEncoder(conn).Encode(answer)
}

// fakeWorker can only issue one request, on the connection the supervisor opened.
func fakeWorker(listener net.Listener, key string) {
	conn, err := listener.Accept()
	listener.Close()
	if err != nil {
		return
	}
	link, err := provider.ClientLink(context.Background(), conn)
	if err != nil {
		conn.Close()
		return
	}
	defer link.Close()
	path := "http://dyna/operation"
	if os.Getenv("FAKE_SMOKE") != "" {
		path = "http://dyna/fixture"
	}
	req, _ := http.NewRequest("POST", path, strings.NewReader(key))
	resp, err := link.RoundTrip(req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// Nothing listening yet, or a worker that died before the engine reached it, is a broken link and never a lost runtime. Only
// the first proves that the manager never had the request.
func TestUnreachableSocketsOnlyBreakTheLink(t *testing.T) {
	s, a := fixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	status := filepath.Join(s.Layout.Data, "status")
	if err := os.WriteFile(status, []byte("/tmp/dead-worker"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(t.Context(), a, "session", "generation", http.NotFoundHandler()); err != ErrDisconnected {
		t.Fatalf("dead worker: %v", err)
	}
	if err := os.Remove(filepath.Join(containerRoot(os.Getpid()), provider.Control)); err != nil {
		t.Fatal(err)
	}
	for operation, err := range map[string]error{
		"resume": s.Resume(t.Context(), a, "session", "generation", http.NotFoundHandler()),
		"retire": s.Retire(t.Context(), a, "session", "generation"),
	} {
		if !errors.Is(err, ErrLinkNotStarted) || !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrRuntimeLost) {
			t.Fatalf("%s without a manager: %v", operation, err)
		}
	}
}
