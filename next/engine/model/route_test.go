package model

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/crypto/bcrypt"
)

func TestRouteSwapsKeyAndSetsAffinity(t *testing.T) {
	up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("X-Api-Key") != "secret" || r.Header.Get("X-Claude-Code-Session-Id") != "session" || r.Header.Get("X-Dyna-Eligible-Auth") != "Y3JlZGVudGlhbA" {
			t.Errorf("wrong request: %s %v", r.URL.Path, r.Header)
		}
		w.WriteHeader(204)
	}))
	defer up.Close()
	target := up.Listener.Addr().String()
	req := httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed"}`))
	req.Header.Set("Connection", "X-Dyna-Eligible-Auth")
	req.Header.Set("X-Dyna-Eligible-Auth", "spoof")
	req.Header.Set("X-Api-Key", "box")
	req.Header.Set("Authorization", "Bearer box")
	w := httptest.NewRecorder()
	Handler(target, "secret", "session", []string{"allowed"}, Static([]string{"credential"}, "", nil)).ServeHTTP(w, req)
	if w.Code != 204 {
		t.Fatalf("status %d", w.Code)
	}
}

func pinnedRoute(t *testing.T, pinned string, headers map[string]string) string {
	t.Helper()
	var got string
	var present bool
	up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values, ok := r.Header["X-Dyna-Pinned-Auth"]
		present = ok
		got = strings.Join(values, "|")
		w.WriteHeader(204)
	}))
	defer up.Close()
	req := httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed"}`))
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	Handler(up.Listener.Addr().String(), "secret", "session", []string{"allowed"}, Static([]string{"credential"}, pinned, nil)).ServeHTTP(w, req)
	if w.Code != 204 {
		t.Fatalf("status %d", w.Code)
	}
	if pinned == "" && present {
		t.Fatalf("a pin reached the proxy on Automatic: %q", got)
	}
	return got
}

func TestRouteSendsTheStoredPin(t *testing.T) {
	if got := pinnedRoute(t, "credential", nil); got != "Y3JlZGVudGlhbA" {
		t.Fatalf("pin = %q", got)
	}
}

// A box can only send headers, so each way of sending one must lose to the store.
func TestBoxCannotSetOrOverrideThePin(t *testing.T) {
	spoof := "c3Bvb2Y" // "spoof"
	for name, headers := range map[string]map[string]string{
		"plain":      {"X-Dyna-Pinned-Auth": spoof},
		"lower case": {"x-dyna-pinned-auth": spoof},
		"connection": {"X-Dyna-Pinned-Auth": spoof, "Connection": "X-Dyna-Pinned-Auth"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := pinnedRoute(t, "", headers); got != "" {
				t.Fatalf("Automatic carried %q", got)
			}
			if got := pinnedRoute(t, "credential", headers); got != "Y3JlZGVudGlhbA" {
				t.Fatalf("pin = %q", got)
			}
		})
	}
}

func TestRouteRefusesForbiddenModel(t *testing.T) {
	called := false
	up := unixServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer up.Close()
	target := up.Listener.Addr().String()
	w := httptest.NewRecorder()
	Handler(target, "secret", "session", nil, Static(nil, "", nil)).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"other"}`)))
	if w.Code != 403 || called {
		t.Fatalf("status %d, called %v", w.Code, called)
	}
}

func TestRouteStreamsAndDoesNotRetry(t *testing.T) {
	calls := 0
	up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(503)
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		io.WriteString(w, "data: two\n\n")
	}))
	defer up.Close()
	target := up.Listener.Addr().String()
	w := httptest.NewRecorder()
	Handler(target, "secret", "session", []string{"allowed"}, Static([]string{"credential"}, "", nil)).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed"}`)))
	if calls != 1 || w.Code != 503 || w.Body.String() != "data: one\n\ndata: two\n\n" || !w.Flushed {
		t.Fatalf("calls %d status %d body %q flushed %v", calls, w.Code, w.Body.String(), w.Flushed)
	}
}

func TestRouteRejectsURLSelectedModel(t *testing.T) {
	called := false
	up := unixServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer up.Close()
	target := up.Listener.Addr().String()
	w := httptest.NewRecorder()
	Handler(target, "secret", "session", []string{"allowed"}, Static([]string{"credential"}, "", nil)).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1beta/models/forbidden:generateContent", strings.NewReader(`{"model":"allowed"}`)))
	if w.Code != http.StatusNotFound || called {
		t.Fatalf("status %d, called %v", w.Code, called)
	}
}

func TestRouteRejectsAmbiguousModel(t *testing.T) {
	target := filepath.Join(t.TempDir(), "unused.sock")
	w := httptest.NewRecorder()
	Handler(target, "secret", "session", []string{"allowed"}, Static([]string{"credential"}, "", nil)).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed","model":"other"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d", w.Code)
	}
}

func TestProxyConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cliproxy")
	proxy, err := NewProxy(dir, filepath.Join(dir, "auth-v2"), "management-key")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Listener.Close() })
	path := filepath.Join(dir, "config.yaml")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config mode: %v, %v", info, err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestRetry != 0 || cfg.MaxRetryInterval != 300 {
		t.Fatalf("proxy retries = %d, max retry interval = %ds; want 0, 300s", cfg.RequestRetry, cfg.MaxRetryInterval)
	}
	// Check 7: StrictMode lives only in claude-api-key cloak blocks, so no key means strict cloak stays off.
	if !cfg.RemoteManagement.AllowRemote || cfg.RemoteManagement.SecretKey == "" || len(cfg.APIKeys) != 1 || !cfg.Routing.SessionAffinity || cfg.Routing.Strategy != "soonest-reset" || len(cfg.ClaudeKey) != 0 {
		t.Fatal("proxy config violates the management or affinity policy")
	}
	if bcrypt.CompareHashAndPassword([]byte(cfg.RemoteManagement.SecretKey), []byte("management-key")) != nil {
		t.Fatal("management key does not authenticate")
	}
	info, err = os.Stat(filepath.Join(dir, "auth-v2"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("auth mode: %v, %v", info, err)
	}
}

// unixServer serves handler on a unix socket. It reads each request's body whole before the handler runs: a handler that
// answered without reading it let the server close the connection while the proxy was still writing, and the proxy answered
// 502 (broken pipe) about once in 500 runs.
func unixServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the request: %v", err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	_ = up.Listener.Close()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "up.sock"))
	if err != nil {
		t.Fatal(err)
	}
	up.Listener = listener
	up.Start()
	return up
}

func TestProxyPreservesNonSocket(t *testing.T) {
	dir := t.TempDir()
	proxyDir := filepath.Join(dir, "cliproxy")
	if err := os.Mkdir(proxyDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(proxyDir, "proxy.sock")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if proxy, err := NewProxy(proxyDir, filepath.Join(proxyDir, "auth-v2"), "key"); err == nil {
		proxy.Listener.Close()
		t.Fatal("accepted non-socket")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep" {
		t.Fatalf("file changed: %q %v", data, err)
	}
}

func TestEachNamedWorkerKeepsAnAffinity(t *testing.T) {
	var got []string
	up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Claude-Code-Session-Id")+"|"+r.Header.Get(contract.WorkerHeader))
		w.WriteHeader(204)
	}))
	defer up.Close()
	send := func(worker string) {
		req := httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed"}`))
		if worker != "" {
			req.Header.Set(contract.WorkerHeader, worker)
		}
		Handler(up.Listener.Addr().String(), "secret", "session", []string{"allowed"}, Static([]string{"credential"}, "", nil)).ServeHTTP(httptest.NewRecorder(), req)
	}
	send("w1")
	send("")
	if len(got) != 2 || got[0] != "session/w1|" || got[1] != "session|" {
		t.Fatalf("got %q: a named worker divides the affinity, and the header stops at the route", got)
	}
}

// The room's preference comes from the store, and a box's header never reaches the proxy.
func TestRouteSendsTheStoredPreference(t *testing.T) {
	for _, tc := range []struct {
		preferred []string
		want      string
	}{{nil, ""}, {[]string{"a", "b"}, "YQ,Yg"}} {
		var got []string
		up := unixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header["X-Dyna-Preferred-Auth"]
			w.WriteHeader(204)
		}))
		req := httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"allowed"}`))
		req.Header.Set("X-Dyna-Preferred-Auth", "c3Bvb2Y")
		req.Header.Set("Connection", "X-Dyna-Preferred-Auth")
		Handler(up.Listener.Addr().String(), "secret", "session", []string{"allowed"}, Static([]string{"a", "b"}, "", tc.preferred)).ServeHTTP(httptest.NewRecorder(), req)
		up.Close()
		if strings.Join(got, "|") != tc.want || (tc.want == "" && got != nil) {
			t.Fatalf("preferred %v: proxy got %q", tc.preferred, got)
		}
	}
}
