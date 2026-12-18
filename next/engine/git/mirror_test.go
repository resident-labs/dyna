package git

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
)

func TestGitRunnerCancellationStopsHTTPHelper(t *testing.T) {
	// git-remote-http inherits git's stderr pipe. Hold its request open
	// until the helper itself exits, even if the parent git is gone.
	started, disconnected := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		close(started)
		select {
		case <-req.Context().Done():
			close(disconnected)
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := GitRunner{}.Run(ctx, nil, "-c", "http.proxy=", "ls-remote", server.URL)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("git exited before the request: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("git did not start the request")
	}
	cancel()
	deadline := time.After(time.Second)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled git succeeded")
		}
	case <-deadline:
		t.Fatal("git waited for its helper's pipes")
	}
	select {
	case <-disconnected:
	case <-deadline:
		t.Fatal("git-remote-http survived cancellation")
	}
}

func TestMirrorHTTPStallSettings(t *testing.T) {
	t.Setenv("GIT_HTTP_LOW_SPEED_LIMIT", "999")
	t.Setenv("GIT_HTTP_LOW_SPEED_TIME", "999")
	m := Mirror{Token: "secret"}
	env, err := m.authEnv(t.Context(), "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	out, err := GitRunner{}.Run(t.Context(), env, "-c", `alias.settings=!echo "$GIT_HTTP_LOW_SPEED_LIMIT $GIT_HTTP_LOW_SPEED_TIME $GIT_TERMINAL_PROMPT"`, "settings")
	if err != nil || string(out) != "1 30 0\n" {
		t.Fatalf("git HTTP settings: %q, %v", out, err)
	}
}

type fakeRunner struct {
	calls    [][]string
	fail     string
	remote   string
	head     string
	branches string // what for-each-ref prints
}

func (r *fakeRunner) Run(_ context.Context, _ []string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	for _, arg := range args {
		if arg == r.fail && r.fail != "" {
			return nil, errors.New("git failed")
		}
	}
	if args[0] == "clone" {
		return nil, os.MkdirAll(args[len(args)-1], 0700)
	}
	if args[0] == "ls-remote" {
		return []byte(r.remote), nil
	}
	if len(args) > 2 && args[2] == "ls-remote" {
		return []byte("ref: refs/heads/new-default\tHEAD\nabc\tHEAD\n"), nil
	}
	if len(args) > 2 && args[2] == "for-each-ref" {
		return []byte(r.branches), nil
	}
	if len(args) > 2 && args[2] == "symbolic-ref" {
		if args[3] == "HEAD" {
			r.head = strings.TrimPrefix(args[4], "refs/heads/")
			return nil, nil
		}
		if r.head == "" {
			r.head = "main"
		}
		return []byte(r.head + "\n"), nil
	}
	return nil, nil
}

type fakeCache struct {
	called bool
	mirror string
	refs   []string
}

func (c *fakeCache) PushCache(_ context.Context, mirror, _ string, refs []string) error {
	c.called = true
	c.mirror = mirror
	c.refs = refs
	return nil
}
func TestPrepareFetchesBeforePushingCache(t *testing.T) {
	r := &fakeRunner{}
	c := &fakeCache{}
	dir := t.TempDir()
	m := &Mirror{Layout: box.Layout{Data: dir, HostData: "/host"}, Token: "secret", Runner: r}
	result, err := m.Prepare(context.Background(), c, "owner/repo", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 2 || r.calls[0][0] != "clone" || r.calls[0][1] != "--bare" || !c.called || c.mirror != filepath.Join(dir, "git/owner/repo.git") || result.Cache != "/host/git/owner/repo.git" || result.Base != "main" || len(c.refs) != 1 || c.refs[0] != "+refs/heads/*:refs/heads/*" {
		t.Fatalf("calls %v, repo %+v, host %+v", r.calls, result, c)
	}
	for _, call := range r.calls {
		if strings.Contains(strings.Join(call, " "), "secret") {
			t.Fatal("token in command arguments")
		}
	}
}
func TestPrepareRefreshesDefaultBranch(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "git/owner/repo.git"), 0700); err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{}
	m := &Mirror{Layout: box.Layout{Data: dir, HostData: "/host"}, Token: "secret", Runner: r}
	result, err := m.Prepare(context.Background(), &fakeCache{}, "owner/repo", true)
	if err != nil || result.Base != "new-default" {
		t.Fatalf("base %q, error %v", result.Base, err)
	}
	var fetched, changed bool
	for _, call := range r.calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "fetch --prune --no-tags origin +refs/heads/*:refs/heads/*") {
			fetched = true
		}
		if strings.Contains(args, "symbolic-ref HEAD refs/heads/new-default") {
			changed = true
		}
	}
	if !fetched || !changed {
		t.Fatalf("calls %v", r.calls)
	}
}

func TestRemoteBranchReadsExactRefAndDefaultTogether(t *testing.T) {
	r := &fakeRunner{remote: "ref: refs/heads/team/main\tHEAD\nabc\tHEAD\nabc\trefs/heads/other/refs/heads/helper/feature\n"}
	repos := &Repositories{Mirror: &Mirror{Token: "secret", Runner: r}}
	exists, base, err := repos.RemoteBranch(t.Context(), "owner/repo", "helper/feature")
	if err != nil || exists || base != "team/main" {
		t.Fatalf("suffix match: exists %v, base %q, err %v", exists, base, err)
	}
	if len(r.calls) != 1 || strings.Join(r.calls[0], " ") != "ls-remote --symref https://github.com/owner/repo.git HEAD refs/heads/helper/feature" {
		t.Fatalf("calls %v", r.calls)
	}
	r.remote = "abc\tHEAD\nabc\trefs/heads/helper/feature\n"
	if _, _, err := repos.RemoteBranch(t.Context(), "owner/repo", "helper/feature"); err == nil {
		t.Error("accepted a head without a known default")
	}
}

func TestPrepareRejectsMissingToken(t *testing.T) {
	m := &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Runner: &fakeRunner{}}
	_, err := m.Prepare(context.Background(), &fakeCache{}, "owner/repo", true)
	var missing MissingTokenError
	if !errors.As(err, &missing) {
		t.Fatalf("expected missing-token error, got %v", err)
	}
}

func TestPrepareDoesNotPushWhenCloneFails(t *testing.T) {
	r := &fakeRunner{fail: "clone"}
	c := &fakeCache{}
	m := &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "secret", Runner: r}
	_, err := m.Prepare(context.Background(), c, "owner/repo", true)
	if err == nil || c.called {
		t.Fatalf("error %v, cache called %v", err, c.called)
	}
}
