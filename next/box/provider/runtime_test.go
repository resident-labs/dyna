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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

// TestMain lets the real process manager launch an isolated worker, without a
// container runtime or a provider. A channel reconnect repeats only the GET.
func TestMain(m *testing.M) {
	if len(os.Args) != 2 || os.Args[1] != "provider-worker" {
		os.Exit(m.Run())
	}
	err := Worker(context.Background(), func(ctx context.Context, client *http.Client) error {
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
			resp, err = client.Do(req)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWorkerSurvivesReconnectAndRetiresWithoutReplaying(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_KEY", "not for a conversation")
	socket := filepath.Join(t.TempDir(), "control")
	done := make(chan error, 1)
	go func() { done <- supervise(ctx, socket, binary) }()
	defer func() { cancel(); <-done }()
	if err = link(ctx, socket, request{Operation: "probe"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	calls := make(chan string, 10)
	type connection struct {
		home  string
		close func()
	}
	attach := func(key string) connection {
		t.Helper()
		server, client := net.Pipe()
		go func() { defer client.Close(); _ = link(ctx, socket, request{"attach", key}, client, client) }()
		got := make(chan string, 1)
		go new(http2.Server).ServeConn(server, &http2.ServeConnOpts{Context: ctx, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/call":
				data, _ := io.ReadAll(r.Body)
				calls <- string(data)
			case "/channel":
				got <- r.Header.Get("Home")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		})})
		select {
		case home := <-got:
			return connection{home, func() { server.Close() }}
		case <-ctx.Done():
			t.Fatal("worker did not open channel")
			return connection{}
		}
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	a := attach(first)
	b := attach(second)
	defer b.close()
	if a.home == "" || a.home == b.home || <-calls != a.home || <-calls != b.home {
		t.Fatal("workers did not get independent homes")
	}
	a.close()
	again := attach(first)
	defer again.close()
	if again.home != a.home || len(calls) != 0 {
		t.Fatal("reconnect replaced worker or repeated a call")
	}
	for range 2 {
		if err := link(ctx, socket, request{"retire", first}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(a.home); !os.IsNotExist(err) {
		t.Errorf("retired native state remains: %v", err)
	}
	if err := link(ctx, socket, request{"attach", first}, nil, nil); err == nil {
		t.Fatal("retired generation reopened")
	}
	if _, err := os.Stat(b.home); err != nil {
		t.Fatal("retiring A removed B")
	}
	if err := link(ctx, socket, request{"retire", second}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestControlRejectsUnrecognizedRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(t.TempDir(), "control")
	go supervise(ctx, socket, "/missing")
	if err := link(ctx, socket, request{Operation: "probe"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, req := range []request{{"attach", ".."}, {"unknown", strings.Repeat("a", 64)}, {"attach", strings.Repeat("c", 64)}} {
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
