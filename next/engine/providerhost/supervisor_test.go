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
)

// A scope runs the command synchronously with the caller's environment
// and stdio. Only the detached launch should move out of the engine unit.
const scopeFixture = `#!/bin/sh
set -eu
test "$1 $2 $3 $4" = '--user --scope --quiet --collect'
test "$5" = '--description=Dyna provider monitor'
shift 5
if test "$1" = --expand-environment=no; then shift; else
 case "$*" in *'$'*|*'%'*) exit 125;; esac
fi
test "$1 $2 $3 $4" = '-- podman run --detach'
test ! -e "$FAKE_PODMAN/no-scope" || exit 1
shift
export FIXTURE_SCOPE=1
exec "$@"
`

// The fixture deliberately has no real container runtime. Names can be reused;
// an exec or rm by name, rather than a verified ID, always fails.
const podmanFixture = `#!/bin/sh
set -eu
cd "$FAKE_PODMAN"
printf '%s\n' "$*" >>log
if test -f busy; then
 case "$(cat busy)" in "$1"|"$1 $2") rm busy; exit 125;; esac
fi
case "$1" in
 container)
  case "$2" in
   exists) test ! -e unknown || exit 125; test -f "$3";;
   inspect)
    test "$3" = --format
    if test "$4" = '{{.ID}} {{.HostConfig.Memory}}'; then
      test "$5" = --
      shift 5
      for id do
        test ! -e skip-budget || continue
        echo "$id $(cat "$id.limit")"
      done
      exit 0
    fi
    test "$4" = '{{.ID}} {{.State.Running}} {{index .Config.Labels "dyna.provider.activation"}} {{.State.Pid}}'
    test ! -e bad-inspect || exit 125
    pid=${FAKE_INIT_PID-$PPID}
    if test -e dead-init; then pid=$$; fi # inspect has exited by the time lookup checks
    metadata=$(cat "$5")
    echo "$metadata $pid";;
  esac;;
 ps)
  test "$3" = --filter
  case "$4" in
   label=dyna.provider.activation=*)
    for f in *.limit; do if test -f "$f" && grep -qs " ${4##*=}$" "$(cat "${f%.limit}")"; then echo "${f%.limit}"; fi; done
    exit 0;;
  esac
  test "$4" = label=dyna.provider.activation
  test "$2" = --all && test "$5" = --quiet && test "$6" = --no-trunc || exit 125
  for f in *.limit; do if test -f "$f"; then echo "${f%.limit}"; fi; done;;
 run)
  test "${FIXTURE_SCOPE:-}" = 1
  case "$*" in
   *" /opt/dyna/runtime provider-runtime "*) exit 125;;
   *" --init=false --entrypoint=/opt/dyna/runtime localhost/"*" provider-runtime "*) ;;
   *) exit 125;;
  esac
  if test -n "${FIXTURE_LAUNCHER:-}"; then
   printf x >ready
   read -r ack <resume
  fi
  test ! -f "$5" || exit 125
  id=$(printf '%s' "$7" | sha256sum | cut -d' ' -f1)
  echo "$id true ${7#*=}" > "$5"
  echo "$5" > "$id"
  for arg do
    case "$arg" in
      *:/scratch:rw,*) scratch=${arg%:/scratch:*}; stat -c '%d:%i' "$scratch" > "$id.bind";;
    esac
  done
  case "$*" in
    *" --memory=1g "*" provider-runtime smoke-worker 1"*) echo 1073741824 > "$id.limit";;
    *" --memory=2g "*" provider-runtime pig 2"*) echo 2147483648 > "$id.limit";;
    *" --memory=4g "*" 4"*) echo 4294967296 > "$id.limit";;
    *" --cpus=4 --memory=8g --memory-swap=8g --pids-limit=2048 "*" provider-runtime agy 8"*) echo 8589934592 > "$id.limit";;
    *) exit 125;;
  esac
  if test -e "$scratch/.incoming"; then
    test ! -e fail-transfer || exit 125
    mv "$scratch/.incoming" "$scratch/.restored"
  fi
  if test -e changed-id; then printf '%064d\n' 1; else echo "$id"; fi
  test ! -e bad-run;;
 kill)
  test "$2" = --signal=KILL
  file=$(cat "$3")
  sed -i 's/ true / false /' "$file";;
 rm)
  file=$(cat "$4")
  if test -e replace-at-rm; then
   sed -i "s/^[^ ]*/$(printf '%064d' 1)/" "$file"
   exit 125
  fi
  if test ! -e stuck; then rm "$file" "$4" "$4.limit"; fi
  if test -e busy-after-rm; then echo 'container exists' >busy; fi
  test ! -e lost-rm-reply;;
 exec)
  if test "$2" = '-i'; then
   test -f "$3"
   test "$8" = "fixture-runtime-boot"
   if test -e failed-exec; then echo 'cannot exec in a stopped container' >&2; exit 255; fi
   if test "$6" = retire && test -e failed-retire; then exit 125; fi
   if test -e status; then cat status; exit; fi
   if test "$6" = retire; then touch "$3-$7.retired"; exit; fi
   if test -e "$3-$7.retired"; then printf '%s' '-'; exit; fi
   exec "$TEST_BINARY" fixture-link "$7"
  else
   if test "$3" = stat; then
     test "$4 $5 $6" = '-c %d:%i /scratch'
     cat "$2.bind"; exit
   fi
   test -f "$2"; test "$5" = probe; test ! -e unready
   if test -e changed-process; then echo new >process-incarnation; fi
   if test -e changed-capture; then touch missing-capture; fi
   if test -e busy-after-probe; then touch busy-capture; fi
   if test -e malformed-boot; then echo 'PRIVATE SENTINEL'; exit; fi
   if test -e receipt-failure; then touch "$FAKE_RECEIPT_BLOCK"; fi
   if test -e rebooted; then printf replacement-boot-id; else printf fixture-runtime-boot; fi
  fi;;
 *) exit 125;;
esac
`

// The local metadata collector emits one opaque fingerprint. The Podman
// package owns normalization and process inspection; only the supervisor's
// two observations and the readiness probe between them matter here.
const captureFixture = `#!/bin/sh
set -eu
cd "$FAKE_PODMAN"
test "$3" = -- && test "${#4}" = 64 && test -f "$4" && test "${#5}" = 64 || exit 1
echo capture >>log
if test -e busy-capture; then rm busy-capture; exit 60; fi
if test -e missing-capture; then echo 'PRIVATE SENTINEL' >&2; exit 47; fi
if test -e process-incarnation; then printf '%064d\n' 2; else printf '%064d\n' 1; fi
`

func fixture(t *testing.T) (*Supervisor, private.Activation) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "systemctl"), []byte(egressSystemctl), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "systemd-run"), []byte(scopeFixture), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "podman"), []byte(podmanFixture), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "perl"), []byte(captureFixture), 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_BINARY", binary)
	t.Setenv("XDG_CACHE_HOME", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_PODMAN", root)
	// Unix sockets have a fixed path budget, including the test name.
	runtimeDir, err := os.MkdirTemp("", "xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtimeDir) })
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	meminfo := filepath.Join(root, "meminfo")
	if err := os.WriteFile(meminfo, []byte("MemTotal: 32006052 kB\nMemAvailable: 23068672 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return fixtureSupervisor(root, binary)
}

func fixtureSupervisor(root, binary string) (*Supervisor, private.Activation) {
	return &Supervisor{Layout: box.Layout{HostData: root, Data: root}, Binary: binary, meminfo: filepath.Join(root, "meminfo")}, private.Activation{Provider: contract.ProviderOpenAI, Account: "A-private-id", Generation: 11}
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
	if strings.Count(commands, "run --detach") != 4 || strings.Contains(commands, string(a.Account)) || strings.Count(commands, "--volume") != 8 {
		t.Fatalf("unexpected launch: %s", commands)
	}
	for _, flag := range []string{"--network=none", "--read-only", "--cap-drop=all", "--pull=never", "--http-proxy=false", runtimeBinary + ":ro", provider.ScratchDir + ":rw,nosuid,nodev,rprivate"} {
		if strings.Count(commands, flag) != 4 {
			t.Errorf("missing %s on every launch", flag)
		}
	}
}

func TestScopeRequiredOnlyForFreshLaunch(t *testing.T) {
	s, a := fixture(t)
	s.Binary = filepath.Join(s.Layout.Data, "${HOME} %u", "dyna")
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logCalls(t), s.Binary+":"+runtimeBinary+":ro") {
		t.Fatal("systemd expanded a literal mount path")
	}
	if err := os.WriteFile(filepath.Join(s.Layout.Data, "no-scope"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal("existing runtime required a new scope", err)
	}
	if err := s.StopPublished(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	a.Generation++
	if err := s.Start(t.Context(), a); err == nil || strings.Count(logCalls(t), "run --detach") != 1 {
		t.Fatal("launched inside the engine after scope refusal")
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
	dir, err := egressDir(a)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(commands, "opaque-test-token") || strings.Count(commands, "--volume") != 5 || !strings.Contains(commands, dir+":"+provider.EgressDir+":ro") || !strings.Contains(commands, token+":"+provider.TokenPath+":ro") || !strings.Contains(commands, s.Layout.HostAgyBinary()+":"+box.AgyBinary+":ro") {
		t.Fatal("wrong activation mounts")
	}
	path := filepath.Join(dir, provider.EgressSocket)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("start opened network access without a link")
	}
	unit := fixtureEgress(t, s, a)
	s.ActivationServes = func(context.Context, private.Activation) (bool, error) { return true, nil }
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			t.Error("no egress socket by first request")
		}
	})
	if err := s.Serve(t.Context(), a, "A", "1", handler); !errors.Is(err, ErrDisconnected) {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit.gate); !os.IsNotExist(err) {
		t.Fatal("last disconnected link left gate behind")
	}
	if err := s.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("stop left the activation directory behind")
	}
}

// The exec fixture gets the real host socketpair. It can only issue requests
// on the one HTTP/2 connection passed by the supervisor.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "provider-egress" {
		if ServeEgress(context.Background(), os.Args[2]) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) != 3 || os.Args[1] != "fixture-link" {
		os.Exit(m.Run())
	}
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	io.WriteString(conn, provider.LinkReady)
	link, err := provider.ClientLink(context.Background(), conn)
	if err != nil {
		os.Exit(2)
	}
	path := "http://dyna/operation"
	if os.Getenv("FAKE_SMOKE") != "" {
		path = "http://dyna/fixture"
	}
	req, _ := http.NewRequest("POST", path, strings.NewReader(os.Args[2]))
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

// A canceled delivery.done can return a terminal HTTP 503 while a worker is
// still reading the stream. The socket must be gone before the handler sees
// cancellation, and no link may still be serving when store teardown begins.
func TestCloseLinksCutsTransportBeforeCancelingRequests(t *testing.T) {
	s, a := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	links, disconnect := context.WithCancelCause(ctx)
	defer disconnect(nil)
	stopping := errors.New("engine stopping")
	ready := make(chan struct{})
	canceled := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(ready)
		<-r.Context().Done()
		if errors.Is(context.Cause(r.Context()), stopping) {
			t.Error("handler canceled directly by shutdown, not socket closure")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		close(canceled)
	})
	done := make(chan error, 1)
	go func() { done <- s.Serve(links, a, "session", "first", handler) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("unexpected disconnect: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	s.linksMu.Lock()
	var conn net.Conn
	for c := range s.links {
		conn = c
	}
	s.linksMu.Unlock()
	if conn == nil {
		t.Fatal("serving without a tracked socket")
	}
	disconnect(stopping)
	s.CloseLinks()
	if err := conn.SetWriteDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("open socket after cutoff: %v", err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("socket close did not cancel handler")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("disconnect: %v", err)
	}
	if err := s.Resume(ctx, a, "session", "first", handler); !errors.Is(err, context.Canceled) {
		t.Fatalf("late link: %v", err)
	}
}

func TestBootReceiptSurvivesDeployButCannotBindRestartedRuntime(t *testing.T) {
	s, a := fixture(t)
	ctx := t.Context()
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	s = &Supervisor{Layout: s.Layout, Binary: s.Binary}
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Layout.HostData, "rebooted"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, a); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("different boot: %v", err)
	}
	for status, want := range map[string]error{
		provider.RuntimeLost: ErrRuntimeLost, provider.ConversationLost: ErrConversationLost,
		provider.AtCapacity: ErrCapacity, provider.Unconfirmed: ErrRetirementUnconfirmed,
		provider.TaskPressure: ErrTaskPressure, provider.MemoryPressure: ErrMemoryPressure,
	} {
		if err := os.WriteFile(filepath.Join(s.Layout.HostData, "status"), []byte(status), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.Serve(ctx, a, "session", "generation", http.NotFoundHandler()); !errors.Is(err, want) {
			t.Fatalf("status %q: %v, want %v", status, err, want)
		}
	}
	if err := s.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, a); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("absent container relaunched for old generation: %v", err)
	}
	if err := s.Serve(ctx, a, "session", "generation", http.NotFoundHandler()); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("missing runtime: %v", err)
	}
	if strings.Count(logCalls(t), "run --detach") != 1 {
		t.Fatal("attempted replacement with stale activation")
	}
}

func TestConcurrentProviderBudgetIncludesIdleContainers(t *testing.T) {
	s, a := fixture(t)
	if err := os.WriteFile(s.meminfo, []byte("MemTotal: 14680064 kB\nMemAvailable: 13631488 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 6)
	for _, p := range []contract.AccountProvider{"a", "b", "c", "d", "e", "f"} {
		target := a
		target.Provider = p
		go func() { results <- s.Start(t.Context(), target) }()
	}
	denied := 0
	for range 6 {
		err := <-results
		if errors.Is(err, ErrCapacity) {
			denied++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	commands := logCalls(t)
	if denied != 1 || strings.Count(commands, "run --detach") != 5 {
		t.Fatalf("concurrent provider budget: denied %d", denied)
	}
	for _, flag := range []string{"--cpus=2", "--memory=2g", "--memory-swap=2g", "--pids-limit=1024", "size=512m"} {
		if strings.Count(commands, flag) != 5 {
			t.Errorf("missing %s", flag)
		}
	}
}

func TestSmokeUsesNoVendorOrWorkspaceAndVerifiesRemoval(t *testing.T) {
	fixture(t)
	t.Setenv("FAKE_SMOKE", "1")
	var report strings.Builder
	if err := Smoke(t.Context(), &report, ""); err != nil {
		t.Fatal(err)
	}
	commands := logCalls(t)
	if !strings.Contains(commands, "provider-runtime smoke-worker 1") || strings.Contains(commands, "agy") || strings.Count(commands, "--volume") != 2 || !strings.Contains(report.String(), "Same worker reconnected") || strings.Count(commands, "provider-link resume") != 2 || !strings.Contains(commands, "rm --force") {
		t.Fatalf("unexpected probe: %s", commands)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_PODMAN"), "stuck"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Smoke(t.Context(), io.Discard, ""); err == nil || !strings.Contains(err.Error(), "smoke cleanup") {
		t.Fatalf("unverified cleanup: %v", err)
	}
	if dirs, err := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dyna-provider-smoke-*", "provider-scratch", "*")); err != nil || len(dirs) != 1 {
		t.Fatal("removed the fixture under a possibly live container")
	}
}

func TestStopRequiresReceiptedIDGoneAfterRename(t *testing.T) {
	ctx := t.Context()
	s, a := fixture(t)
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	id, _, err := lookup(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	root := s.Layout.Data
	if err := os.Rename(filepath.Join(root, name(a)), filepath.Join(root, "renamed")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Stop(ctx, a); err == nil {
			t.Fatal("rename counted as verified shutdown")
		}
	}
	if strings.Contains(logCalls(t), "rm --force") {
		t.Fatal("removed renamed container")
	}
	if err := os.Remove(filepath.Join(root, id)); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, a); err != nil {
		t.Fatalf("confirmed ID absence: %v", err)
	}
}

func TestFailedLookupDoesNotStartLink(t *testing.T) {
	for adapter, setup := range map[string]func(*testing.T) (*Supervisor, private.Activation){"pig": fixture, "agy": proofFixture} {
		t.Run(adapter, func(t *testing.T) {
			s, a := setup(t)
			ctx := t.Context()
			if err := s.Start(ctx, a); err != nil {
				t.Fatal(err)
			}
			id, _, err := s.receipt(a)
			if err != nil {
				t.Fatal(err)
			}
			check := func(t *testing.T, ctx context.Context) {
				t.Helper()
				if err := s.Retire(ctx, a, "session", "generation"); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrRuntimeLost) {
					t.Fatalf("failed retirement lookup: %v", err)
				}
				for _, err := range []error{
					s.Serve(ctx, a, "session", "generation", http.NotFoundHandler()),
					s.Resume(ctx, a, "session", "generation", http.NotFoundHandler()),
				} {
					if !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrRuntimeLost) || !errors.Is(err, ErrLinkNotStarted) {
						t.Fatalf("failed observation: %v", err)
					}
				}
			}
			for _, fault := range []string{"unknown", "bad-inspect"} {
				path := filepath.Join(s.Layout.Data, fault)
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				check(t, ctx)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			for _, pid := range []string{"", "unknown", "0", "-1", "4294967297"} {
				t.Run("pid="+pid, func(t *testing.T) {
					t.Setenv("FAKE_INIT_PID", pid)
					check(t, ctx)
				})
			}
			expired, cancel := context.WithTimeout(ctx, 0)
			defer cancel()
			check(t, expired)
			if strings.Contains(logCalls(t), "exec -i") {
				t.Fatal("opened a link on an unverified runtime")
			}
			if err := os.WriteFile(filepath.Join(s.Layout.Data, "status"), []byte(provider.AtCapacity), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Resume(ctx, a, "session", "generation", http.NotFoundHandler()); !errors.Is(err, ErrCapacity) {
				t.Fatalf("retry: %v", err)
			}
			if log := logCalls(t); strings.Count(log, "run --detach") != 1 || !strings.Contains(log, "exec -i "+id+" "+runtimeBinary+" provider-link resume ") {
				t.Fatal("did not strictly resume the original runtime")
			}
		})
	}
}

func TestRunningContainerWithoutInit(t *testing.T) {
	for adapter, setup := range map[string]func(*testing.T) (*Supervisor, private.Activation){"pig": fixture, "agy": proofFixture, "vibe": vibeFixture} {
		t.Run(adapter, func(t *testing.T) {
			s, a := setup(t)
			ctx := t.Context()
			if err := s.Start(ctx, a); err != nil {
				t.Fatal(err)
			}
			id, _, err := s.receipt(a)
			if err != nil {
				t.Fatal(err)
			}
			// Even the exact exit code and stderr from conmon aren't proof.
			if err := os.WriteFile(filepath.Join(s.Layout.Data, "failed-exec"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			resume := func() error { return s.Resume(ctx, a, "session", "generation", http.NotFoundHandler()) }
			if err := resume(); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrLinkNotStarted) {
				t.Fatalf("transient exec: %v", err)
			}
			// Now Podman still says running, but the recorded init is dead.
			if err := os.WriteFile(filepath.Join(s.Layout.Data, "dead-init"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := resume(); !errors.Is(err, ErrRuntimeLost) {
				t.Fatalf("strict reconnect: %v", err)
			}
			if err := s.Retire(ctx, a, "session", "generation"); !errors.Is(err, ErrRuntimeLost) {
				t.Fatalf("retirement: %v", err)
			}
			if err := s.Stop(ctx, a); err != nil {
				t.Fatal(err)
			}
			log := logCalls(t)
			removed := "rm --force --time=0 " + id + "\ncontainer exists " + name(a) + "\ncontainer exists " + id + "\n"
			if strings.Count(log, "exec -i ") != 1 || !strings.HasSuffix(log, removed) {
				t.Fatalf("expected no ghost exec and verified removal by ID: %s", log)
			}
		})
	}
}

func proofFixture(t *testing.T) (*Supervisor, private.Activation) {
	t.Helper()
	s, a := fixture(t)
	a.Provider = contract.ProviderAgy
	a.Account = "agy-fixture"
	token := s.Layout.HostAgyToken(string(a.Account))
	if err := os.MkdirAll(filepath.Dir(token), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("synthetic-only"), 0600); err != nil {
		t.Fatal(err)
	}
	return s, a
}

func TestInvalidRuntimeEvidenceDeniesLink(t *testing.T) {
	for adapter, setup := range map[string]func(*testing.T) (*Supervisor, private.Activation){"pig": fixture, "agy": proofFixture} {
		for _, fault := range []string{"absent", "stopped", "foreign", "unlabelled", "invalid-id", "other-id", "no-receipt", "invalid-boot"} {
			t.Run(adapter+"/"+fault, func(t *testing.T) {
				s, a := setup(t)
				if err := s.Start(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				id, _, err := s.receipt(a)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(s.Layout.Data, name(a))
				switch fault {
				case "absent":
					err = os.Remove(path)
				case "stopped":
					err = os.WriteFile(path, []byte(id+" false "+identity(a)), 0600)
				case "foreign":
					err = os.WriteFile(path, []byte(id+" true "+strings.Repeat("a", 64)), 0600)
				case "unlabelled":
					err = os.WriteFile(path, []byte(id+" true"), 0600)
				case "invalid-id":
					err = os.WriteFile(path, []byte("invalid true "+identity(a)), 0600)
				case "other-id":
					err = os.WriteFile(path, []byte(strings.Repeat("a", 64)+" true "+identity(a)), 0600)
				case "no-receipt":
					err = os.Remove(s.Layout.ProviderBoot(identity(a)))
				case "invalid-boot":
					err = os.WriteFile(s.Layout.ProviderBoot(identity(a)), []byte(id+" invalid boot receipt"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Resume(t.Context(), a, "session", "generation", http.NotFoundHandler()); !errors.Is(err, ErrRuntimeLost) || errors.Is(err, ErrDisconnected) {
					t.Fatalf("identity loss: %v", err)
				}
				if strings.Contains(logCalls(t), "exec -i") {
					t.Fatal("opened a link on a lost runtime")
				}
			})
		}
	}
}

func TestProofSmokeUsesInertBindsAndRequiresBothObservations(t *testing.T) {
	for fault, stage := range map[string]string{
		"":                "",
		"changed-id":      "launch-id",
		"missing-capture": "before-probe: tmpfs-options",
		"changed-capture": "after-probe: tmpfs-options",
		"changed-process": "observation-changed",
		"unready":         "probe-exec",
		"malformed-boot":  "probe-receipt",
	} {
		t.Run(fault, func(t *testing.T) {
			s, _ := fixture(t)
			t.Setenv("TMPDIR", s.Layout.Data)
			t.Setenv("FAKE_SMOKE", "1")
			if fault != "" {
				if err := os.WriteFile(filepath.Join(s.Layout.Data, fault), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var report strings.Builder
			err := Smoke(t.Context(), &report, "proof")
			commands := logCalls(t)
			if !strings.Contains(commands, "provider-runtime smoke 4") || !strings.Contains(commands, "--network=none") || strings.Count(commands, "--volume") != 5 || !strings.Contains(commands, "rm --force") {
				t.Fatalf("unexpected proof smoke: %s", commands)
			}
			if strings.Count(commands, "--tmpfs=/tmp:rw,nosuid,nodev,size=1g,mode=1777,rprivate,tmpcopyup ") != 1 {
				t.Fatal("launch did not pin the exact effective /tmp options")
			}
			for _, mount := range []string{s.Binary + ":" + box.AgyBinary + ":ro", "/empty-marker:" + provider.TokenPath + ":ro", "/empty-exit:" + provider.EgressDir + ":ro"} {
				if !strings.Contains(commands, mount) {
					t.Fatalf("missing inert bind %s", mount)
				}
			}
			if dirs, err := filepath.Glob(filepath.Join(s.Layout.Data, "dyna-provider-smoke-*")); err != nil || len(dirs) != 0 {
				t.Fatal("fixture directory left behind")
			}
			if fault != "" {
				want := "provider proof: " + stage
				lost := !strings.HasPrefix(stage, "probe-")
				if err == nil || err.Error() != want || errors.Is(err, ErrRuntimeLost) != lost || strings.Contains(commands, "exec -i") || report.Len() != 0 {
					t.Fatalf("got %v, want %s without attaching", err, want)
				}
				return
			}
			if err != nil || strings.Count(commands, "capture\n") != 2 || !strings.Contains(report.String(), "ownership verified") || !strings.Contains(report.String(), "Same worker reconnected") {
				t.Fatalf("proof smoke: %v %s", err, commands)
			}
		})
	}
}

func TestRetireCommandFailureIsNotADisconnect(t *testing.T) {
	s, a := fixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Layout.Data, "failed-retire"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Retire(t.Context(), a, "session", "generation"); err != ErrRetirementUnconfirmed {
		t.Fatalf("retire: %v", err)
	}
}

func vibeFixture(t *testing.T) (*Supervisor, private.Activation) {
	t.Helper()
	s, a := fixture(t)
	a.Provider = contract.ProviderVibe
	a.Account = "vibe_0123456789abcdef01234567"
	account := s.Layout.HostVibeToken(string(a.Account))
	for _, dir := range []string{account, s.Layout.HostVibeRelease()} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".env", "auth_mechanism.json", "other"} {
		if err := os.WriteFile(filepath.Join(account, name), []byte("PRIVATE SENTINEL"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return s, a
}

func TestVibeBootMountsOnlyItsReleaseAndSignIn(t *testing.T) {
	s, a := vibeFixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	account := s.Layout.HostVibeToken(string(a.Account))
	dir, err := egressDir(a)
	if err != nil {
		t.Fatal(err)
	}
	commands := logCalls(t)
	for _, part := range []string{
		"--volume " + s.Binary + ":" + runtimeBinary + ":ro",
		"--volume " + s.Layout.HostVibeRelease() + ":" + box.VibeDir + ":ro",
		"--volume " + account + "/.env:" + provider.VibeEnv + ":ro",
		"--volume " + account + "/auth_mechanism.json:" + provider.VibeAuth + ":ro",
		"--volume " + dir + ":" + provider.EgressDir + ":ro",
		"--network=none", "--http-proxy=false", "--read-only", "--log-driver=k8s-file", "--log-opt=max-size=1m", "provider-runtime vibe",
	} {
		if !strings.Contains(commands, part) {
			t.Errorf("missing %s", part)
		}
	}
	if strings.Count(commands, "--volume") != 6 || strings.Contains(commands, "PRIVATE SENTINEL") || strings.Contains(commands, "--env") {
		t.Fatal("unexpected Vibe credentials or mounts")
	}
	before, after, ok := strings.Cut(commands, "provider-link probe")
	if !ok || strings.Count(before, "capture\n") != 1 || strings.Count(after, "capture\n") != 1 {
		t.Fatal("probe not bracketed by isolation checks")
	}
	restart := &Supervisor{Layout: s.Layout, Binary: s.Binary}
	if err := restart.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Layout.Data, "rebooted"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := restart.Start(t.Context(), a); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("adopted a new boot: %v", err)
	}
	if strings.Count(logCalls(t), "run --detach") != 1 {
		t.Fatal("recreated the runtime")
	}
	if err := restart.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("left an exit behind")
	}
}

func TestVibeStartFailsClosed(t *testing.T) {
	for _, fault := range []string{"symlink", "changed-process", "missing-capture", "changed-capture"} {
		t.Run(fault, func(t *testing.T) {
			s, a := vibeFixture(t)
			if fault == "symlink" {
				env := filepath.Join(s.Layout.HostVibeToken(string(a.Account)), ".env")
				if err := os.Remove(env); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other", env); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(s.Layout.Data, fault), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), a); err == nil || strings.Contains(err.Error(), "PRIVATE SENTINEL") {
				t.Fatalf("unsafe start: %v", err)
			}
			if fault == "symlink" && strings.Contains(logCalls(t), "run --detach") {
				t.Fatal("indirect credential mounted")
			}
			if id, _, err := s.receipt(a); err != nil || id != "" {
				t.Fatalf("unexpected receipt: %v", err)
			}
			if err := s.Stop(t.Context(), a); err != nil {
				t.Fatal(err)
			}
		})
	}
}
