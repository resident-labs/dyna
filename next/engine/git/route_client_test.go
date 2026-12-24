package git

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// Two sessions share one branch with the git client that boxes have, and read a refusal as agents do.
func TestGitClientsShareABranchThroughTheRoute(t *testing.T) {
	root := t.TempDir()
	seed, remote := filepath.Join(root, "seed"), filepath.Join(root, "github", "owner", "repo.git")
	runReal(t, "", "init", "-b", "main", seed)
	runReal(t, seed, "commit", "--allow-empty", "-m", "first")
	runReal(t, "", "clone", "--bare", seed, remote)
	runReal(t, "", "--git-dir", remote, "config", "http.receivepack", "true")
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(&cgi.Handler{Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + filepath.Join(root, "github"), "GIT_HTTP_EXPORT_ALL=1"}})
	defer github.Close()
	target, err := url.Parse(github.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Each session has a route and a clone of its own.
	clone := func(session contract.SessionID) func(args ...string) (string, bool) {
		route := httptest.NewServer(Handler(target, http.DefaultTransport, "secret", session, "room", routeAccess(), anyBranch, defaultMain))
		t.Cleanup(route.Close)
		dir := filepath.Join(root, string(session))
		runReal(t, "", "clone", route.URL+"/git/owner/repo.git", dir)
		return func(args ...string) (string, bool) {
			cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
			cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
			out, err := cmd.CombinedOutput()
			return string(out), err == nil
		}
	}
	one, two := clone("ses_1"), clone("ses_2")
	for _, step := range []struct {
		name   string
		git    func(...string) (string, bool)
		args   string
		ok     bool
		output string
	}{
		{"one commits", one, "commit --allow-empty -m one", true, ""},
		{"one starts the shared branch", one, "push origin HEAD:shared", true, "new branch"},
		{"two commits", two, "commit --allow-empty -m two", true, ""},
		{"git keeps two from overwriting it", two, "push origin HEAD:shared", false, "fetch first"},
		{"two fetches", two, "fetch origin", true, ""},
		{"two rebases", two, "rebase origin/shared", true, ""},
		{"two pushes on top", two, "push origin HEAD:shared", true, "HEAD -> shared"},
		{"main takes no push", two, "push origin HEAD:main", false, "[remote rejected] HEAD -> main (not allowed: a session can push to any branch but the default, main and master"},
		{"the shared branch is nobody's to delete", one, "push origin --delete shared", false, "delete only its own"},
		{"one pushes its own branch", one, "push origin HEAD:work", true, "new branch"},
		{"one deletes its own branch", one, "push origin --delete work", true, "[deleted]"},
	} {
		if out, ok := step.git(strings.Fields(step.args)...); ok != step.ok || !strings.Contains(out, step.output) {
			t.Fatalf("%s: ok %v, want %v with %q:\n%s", step.name, ok, step.ok, step.output, out)
		}
	}
	log, err := exec.Command("git", "--git-dir", remote, "log", "--format=%s", "shared").Output()
	if err != nil || string(log) != "two\none\nfirst\n" {
		t.Fatalf("shared holds %q, %v", log, err)
	}
}
