package providerhost

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"golang.org/x/net/http2"
)

// The fixture deliberately has no real container runtime. Names can be reused;
// an exec or rm by name, rather than a verified ID, always fails.
const podmanFixture = `#!/bin/sh
set -eu
cd "$FAKE_PODMAN"
printf '%s\n' "$*" >>log
case "$1" in
 container)
  case "$2" in
   exists) test ! -e unknown || exit 125; test -f "$3";;
   inspect)
    test "$3" = --format
    test "$4" = '{{.ID}} {{.State.Running}} {{index .Config.Labels "dyna.provider.activation"}}'
    test ! -e bad-inspect || exit 125
    cat "$5";;
  esac;;
 run)
  test ! -f "$5" || exit 125
  id=$(printf '%s' "$7" | sha256sum | cut -d' ' -f1)
  echo "$id true ${7#*=}" > "$5"
  echo "$5" > "$id"
  test ! -e bad-run;;
 rm)
  file=$(cat "$4")
  if test ! -e stuck; then rm "$file" "$4"; fi;;
 exec)
  if test "$2" = '-i'; then
   test -f "$3"
   test "$6" = retire || exec "$TEST_BINARY" fixture-link "$7"
  else
   test -f "$2"; test "$5" = probe; test ! -e unready
  fi;;
 *) exit 125;;
esac
`

func fixture(t *testing.T) (*Supervisor, private.Activation) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "podman"), []byte(podmanFixture), 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_BINARY", binary)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_PODMAN", root)
	return &Supervisor{Layout: box.Layout{HostData: root}, Binary: binary}, private.Activation{Provider: contract.ProviderOpenAI, Account: "A-private-id", Generation: 11}
}

func logCalls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_PODMAN"), "log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOneRuntimePerProviderAcrossRestarts(t *testing.T) {
	ctx := t.Context()
	s, a := fixture(t)
	b := private.Activation{Provider: a.Provider, Account: "B", Generation: 12}
	other := private.Activation{Provider: contract.ProviderAnthropic, Account: "C", Generation: 13}
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, other); err != nil {
		t.Fatal(err)
	}
	restart := &Supervisor{Layout: s.Layout, Binary: s.Binary}
	if err := restart.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := restart.Start(ctx, b); err == nil {
		t.Fatal("concurrent account accepted")
	}
	if err := restart.Stop(ctx, b); err == nil {
		t.Fatal("wrong owner stopped container")
	}
	if err := restart.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := restart.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := restart.Start(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := restart.Stop(ctx, b); err != nil {
		t.Fatal(err)
	}
	again := a
	again.Generation = 14
	if err := restart.Start(ctx, again); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lookup(ctx, a); err == nil {
		t.Fatal("previous A generation accepted")
	}
	if _, running, err := lookup(ctx, other); err != nil || !running {
		t.Fatalf("other provider stopped: %v", err)
	}
	commands := logCalls(t)
	if strings.Count(commands, "run --detach") != 4 || strings.Contains(commands, string(a.Account)) || strings.Count(commands, "--volume") != 4 {
		t.Fatalf("unexpected launch: %s", commands)
	}
	for _, flag := range []string{"--network=none", "--read-only", "--cap-drop=all", "--pull=never", "--http-proxy=false", runtimeBinary + ":ro"} {
		if strings.Count(commands, flag) != 4 {
			t.Errorf("missing %s on every launch", flag)
		}
	}
}

func TestUnknownShutdownOrFailedStartNeverCountsAsReady(t *testing.T) {
	for _, fault := range []string{"unknown", "bad-inspect", "stuck", "unready", "bad-run"} {
		t.Run(fault, func(t *testing.T) {
			s, a := fixture(t)
			startup := fault == "unready" || fault == "bad-run"
			if !startup {
				if err := s.Start(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(s.Layout.HostData, fault), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if startup {
				if err := s.Start(t.Context(), a); err == nil {
					t.Fatal("unverified startup succeeded")
				}
			} else if err := s.Stop(t.Context(), a); err == nil {
				t.Fatal("unconfirmed stop succeeded")
			}
			a.Generation++
			if err := s.Start(t.Context(), a); err == nil {
				t.Fatal("new generation overlapped old one")
			}
			if strings.Count(logCalls(t), "run --detach") != 1 {
				t.Fatal("second container launched")
			}
		})
	}
}

func TestAgyMountsOneOpaqueTokenAndProgramReadOnly(t *testing.T) {
	s, a := fixture(t)
	a.Provider = contract.ProviderAgy
	for _, id := range []contract.AccountID{"../other", ".", "bad:name", "missing"} {
		a.Account = id
		if err := s.Start(t.Context(), a); err == nil {
			t.Fatalf("accepted %s", id)
		}
	}
	a.Account = "agy_fake"
	token := s.Layout.HostAgyToken(string(a.Account))
	if err := os.MkdirAll(filepath.Dir(token), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", token); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), a); err == nil {
		t.Fatal("accepted token link")
	}
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("opaque-test-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	commands := logCalls(t)
	if strings.Contains(commands, "opaque-test-token") || strings.Count(commands, "--volume") != 3 || !strings.Contains(commands, token+":"+provider.TokenPath+":ro") || !strings.Contains(commands, s.Layout.HostAgyBinary()+":"+box.AgyBinary+":ro") {
		t.Fatal("wrong activation mounts")
	}
}

// The exec fixture gets the real host socketpair. It can only issue requests
// on the one HTTP/2 connection passed by the supervisor.
func TestMain(m *testing.M) {
	if len(os.Args) != 3 || os.Args[1] != "fixture-link" {
		os.Exit(m.Run())
	}
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	link, err := new(http2.Transport).NewClientConn(conn)
	if err != nil {
		os.Exit(2)
	}
	req, _ := http.NewRequest("POST", "http://dyna/operation", strings.NewReader(os.Args[2]))
	resp, err := link.RoundTrip(req)
	if err != nil {
		os.Exit(3)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	link.Close()
	os.Exit(0)
}

func TestServeScopesConversationAndCancelsInflightCall(t *testing.T) {
	s, a := fixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	keys := map[string]bool{}
	for _, item := range []struct {
		session contract.SessionID
		gen     string
	}{{"one", "a"}, {"two", "a"}, {"one", "b"}} {
		work, stop := context.WithCancel(ctx)
		started := make(chan string, 1)
		closed := make(chan struct{})
		done := make(chan error, 1)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(closed)
			data, _ := io.ReadAll(r.Body)
			if r.ProtoMajor != 2 || r.URL.Path != "/operation" {
				t.Errorf("unexpected wire %s %s", r.Proto, r.URL.Path)
			}
			started <- string(data)
			<-r.Context().Done()
		})
		go func() { done <- s.Serve(work, a, item.session, item.gen, handler) }()
		select {
		case key := <-started:
			if len(key) != 64 || keys[key] {
				t.Fatal("worker key reused")
			}
			keys[key] = true
		case err := <-done:
			t.Fatalf("link failed: %v", err)
		case <-ctx.Done():
			t.Fatal("no request")
		}
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("stop: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("link failed to close")
		}
		select {
		case <-closed:
		case <-ctx.Done():
			t.Fatal("handler not canceled")
		}
		if err := s.Retire(ctx, a, item.session, item.gen); err != nil {
			t.Fatal(err)
		}
	}
	a.Generation++
	if err := s.Serve(ctx, a, "one", "c", http.NotFoundHandler()); err == nil {
		t.Fatal("stale generation connected")
	}
	if got := strings.Count(logCalls(t), "provider-link attach"); got != 3 {
		t.Fatalf("unexpected attach count: %d", got)
	}
}
