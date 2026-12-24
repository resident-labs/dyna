package git

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type fakeAccess struct {
	allowed  bool
	name     string
	recorded map[contract.SessionID][]string // a session's branches, newest first
	holders  map[string]contract.SessionID   // the live session that has a branch
	claimed  *claim
}

// claim is what the last ClaimBranch asked for.
type claim struct {
	wanted      string
	unavailable map[string]bool
}

// routeAccess is session ses_1 on branch work; ses_2 holds work-taken.
func routeAccess() fakeAccess {
	return fakeAccess{allowed: true, recorded: map[contract.SessionID][]string{"ses_1": {"work"}}, holders: map[string]contract.SessionID{"work-taken": "ses_2"}}
}

func (a fakeAccess) SessionBranches(_ context.Context, _ contract.RepoName, session contract.SessionID) ([]string, error) {
	return a.recorded[session], nil
}

func (a fakeAccess) BranchHolder(_ context.Context, _ contract.RepoName, branch string) (contract.SessionID, error) {
	return a.holders[branch], nil
}

func (a fakeAccess) ClaimBranch(_ context.Context, _ contract.RepoName, _ contract.SessionID, wanted string, unavailable map[string]bool, _ time.Time) (string, error) {
	*a.claimed = claim{wanted, unavailable}
	return wanted, nil
}

func (a fakeAccess) RoomRepos(context.Context, contract.RoomID) ([]contract.RoomRepo, error) {
	if a.allowed {
		return []contract.RoomRepo{{Repo: "owner/repo"}, {Repo: "owner/other"}}, nil
	}
	return nil, nil
}

func (a fakeAccess) Session(context.Context, contract.SessionID) (store.Session, error) {
	return store.Session{Repo: "owner/repo", Name: a.name}, nil
}

func defaultMain(context.Context, contract.RepoName) (string, error) { return "main", nil }

// ownOnly is a room whose setting opens no branches, and anyBranch one that opens those of owner/repo.
func ownOnly(context.Context, contract.RoomID) (contract.GitHubWrites, error) {
	return contract.GitHubWrites{Repos: []contract.RepoName{"owner/repo"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWritePulls, contract.GitHubWriteActions}}, nil
}

func anyBranch(context.Context, contract.RoomID) (contract.GitHubWrites, error) {
	return contract.GitHubWrites{Repos: []contract.RepoName{"Owner/Repo"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteBranches}}, nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRejectsOtherRooms(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	called := false
	transport := roundTrip(func(*http.Request) (*http.Response, error) { called = true; return nil, nil })
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", fakeAccess{}, ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("GET", "/git/owner/repo.git/info/refs?service=git-upload-pack", nil))
	if w.Code != http.StatusForbidden || called {
		t.Fatalf("status %d, called %v", w.Code, called)
	}
}

type packReader struct {
	header  string
	drained bool
}

func (r *packReader) Read(p []byte) (int, error) {
	if r.header != "" {
		n := copy(p, r.header)
		r.header = r.header[n:]
		return n, nil
	}
	if !r.drained {
		r.drained = true
		return copy(p, "PACK"), nil
	}
	return 0, io.EOF
}

func TestRejectsUnownedPushBeforeUpstream(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	called := false
	transport := roundTrip(func(*http.Request) (*http.Response, error) { called = true; return nil, nil })
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/main\x00report-status\n"
	body := &packReader{header: fmt.Sprintf("%04x%s0000", len(line)+4, line)}
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", body))
	if called || !body.drained || !strings.Contains(w.Body.String(), "ng refs/heads/main not allowed: ") {
		t.Fatalf("upstream called %v, response %q", called, w.Body.String())
	}
}

func TestRejectsSidebandPushWithSidebandReport(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/main\x00report-status side-band-64k\n"
	body := fmt.Sprintf("%04x%s0000PACK", len(line)+4, line)
	w := httptest.NewRecorder()
	Handler(target, roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("upstream called"); return nil, nil }), "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(body)))
	if len(w.Body.Bytes()) < 5 || w.Body.Bytes()[4] != 1 || !strings.Contains(w.Body.String(), "ng refs/heads/main") {
		t.Fatalf("invalid sideband report %q", w.Body.String())
	}
}

func TestForwardsOwnedPushAndReplacesCredential(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/work\x00report-status\n"
	body := fmt.Sprintf("%04x%s0000PACK", len(line)+4, line)
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		got, err := io.ReadAll(r.Body)
		user, pass, ok := r.BasicAuth()
		if err != nil || string(got) != body || !ok || user != "x-access-token" || pass != "secret" || r.URL.Path != "/owner/repo.git/git-receive-pack" {
			t.Fatalf("bad forwarded request: %q %s %v", got, r.URL.Path, err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	req := httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(body))
	req.Header.Set("Authorization", "bad")
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
}

// A room that opens its branches lets a session push to any of them but the protected ones and delete its own. Any other
// room, or a repository the setting does not name, keeps a session to its own.
func TestPushAndDeleteRules(t *testing.T) {
	trunk := func(context.Context, contract.RepoName) (string, error) { return "trunk", nil }
	for _, tc := range []struct {
		ref                   string
		own, open, deleteOpen bool
	}{
		{"refs/heads/work", true, true, true},
		{"refs/heads/work-topic", true, true, true},
		{"refs/heads/work-a.b_c", true, true, true},
		{"refs/heads/work-taken", false, true, false}, // another open session has it
		{"refs/heads/work-", false, true, false},
		{"refs/heads/work-a..b", false, true, false},
		{"refs/heads/work-a.lock", false, true, false},
		{"refs/heads/other", false, true, false},
		{"refs/heads/prod", false, true, false},
		{"refs/heads/feature/x", false, true, false},
		{"refs/heads/trunk", false, false, false}, // the default branch
		{"refs/heads/main", false, false, false},
		{"refs/heads/master", false, false, false},
		{"refs/heads/HEAD", false, false, false},
		{"refs/tags/v1", false, false, false},
		{"refs/dyna/archive/ses_1", false, false, false},
	} {
		for _, push := range []struct {
			name string
			repo string
			room func(context.Context, contract.RoomID) (contract.GitHubWrites, error)
			new  string
			want bool
		}{
			{"push, own only", "repo", ownOnly, "1", tc.own},
			{"push, any branch", "repo", anyBranch, "1", tc.open},
			{"push, a repository the setting leaves out", "other", anyBranch, "1", tc.own},
			{"delete, own only", "repo", ownOnly, "0", tc.own},
			{"delete, any branch", "repo", anyBranch, "0", tc.deleteOpen},
		} {
			line := strings.Repeat("2", 40) + " " + strings.Repeat(push.new, 40) + " " + tc.ref
			if response, forwarded := receivePack(t, routeAccess(), push.room, trunk, push.repo, line); forwarded != push.want {
				t.Errorf("%s of %s: forwarded %v, want %v: %s", push.name, tc.ref, forwarded, push.want, response)
			}
		}
	}
}

// One refused ref refuses the push: git's atomic report has no half.
func TestARefusedRefRefusesTheWholePush(t *testing.T) {
	update := strings.Repeat("2", 40) + " " + strings.Repeat("1", 40) + " refs/heads/"
	remove := strings.Repeat("2", 40) + " " + strings.Repeat("0", 40) + " refs/heads/"
	for name, lines := range map[string][]string{
		"the default branch last": {update + "shared", update + "main"},
		"a deletion last":         {update + "shared", remove + "other"},
		"a deletion first":        {remove + "other", update + "shared"},
	} {
		response, forwarded := receivePack(t, routeAccess(), anyBranch, defaultMain, "repo", lines...)
		if forwarded || strings.Count(response, "ng refs/heads/") != 2 {
			t.Errorf("%s: forwarded %v, %q", name, forwarded, response)
		}
	}
	if response, forwarded := receivePack(t, routeAccess(), anyBranch, defaultMain, "repo", update+"shared", remove+"work-old"); !forwarded {
		t.Errorf("a push with a deletion of its own was refused: %q", response)
	}
}

// Root has no branch of its own, and shares code from its box all the same.
func TestASessionWithNoBranchPushesWhereBranchesAreOpen(t *testing.T) {
	access := routeAccess()
	access.recorded = nil
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/shared"
	if response, forwarded := receivePack(t, access, anyBranch, defaultMain, "repo", line); !forwarded {
		t.Errorf("open: %q", response)
	}
	if response, forwarded := receivePack(t, access, ownOnly, defaultMain, "repo", line); forwarded {
		t.Errorf("own only: %q", response)
	}
}

func TestARefusedPushSaysWhichRuleApplied(t *testing.T) {
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/"
	if response, _ := receivePack(t, routeAccess(), anyBranch, defaultMain, "repo", line+"main"); !strings.Contains(response, "any branch but the default, main and master") {
		t.Errorf("open: %q", response)
	}
	if response, _ := receivePack(t, routeAccess(), ownOnly, defaultMain, "repo", line+"other"); !strings.Contains(response, "only its own branch") || !strings.Contains(response, "githubWrites") {
		t.Errorf("own only: %q", response)
	}
}

// Without the default branch or the room's setting the route cannot tell what is protected, so it forwards nothing.
func TestAPushIsNotForwardedWhenTheRuleCannotBeRead(t *testing.T) {
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/work"
	unknownDefault := func(context.Context, contract.RepoName) (string, error) { return "", io.ErrUnexpectedEOF }
	unknownSetting := func(context.Context, contract.RoomID) (contract.GitHubWrites, error) {
		return contract.GitHubWrites{}, io.ErrUnexpectedEOF
	}
	if response, forwarded := receivePack(t, routeAccess(), anyBranch, unknownDefault, "repo", line); forwarded || !strings.Contains(response, "unavailable") {
		t.Errorf("default branch: forwarded %v, %q", forwarded, response)
	}
	if response, forwarded := receivePack(t, routeAccess(), unknownSetting, defaultMain, "repo", line); forwarded || !strings.Contains(response, "unavailable") {
		t.Errorf("setting: forwarded %v, %q", forwarded, response)
	}
}

// receivePack pushes the given commands to a repository as ses_1, and says whether they were forwarded.
func receivePack(t *testing.T, rooms RoomRepositories, writes func(context.Context, contract.RoomID) (contract.GitHubWrites, error), defaultBranch func(context.Context, contract.RepoName) (string, error), repo string, lines ...string) (string, bool) {
	t.Helper()
	target, _ := url.Parse("https://github.com")
	forwarded := false
	transport := roundTrip(func(*http.Request) (*http.Response, error) {
		forwarded = true
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	var body strings.Builder
	for i, line := range lines {
		if i == 0 {
			line += "\x00report-status"
		}
		fmt.Fprintf(&body, "%04x%s\n", len(line)+5, line)
	}
	body.WriteString("0000PACK")
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", rooms, writes, defaultBranch).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/"+repo+".git/git-receive-pack", strings.NewReader(body.String())))
	return w.Body.String(), forwarded
}

func TestForwardsDeletionOfOwnedStepBranch(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	line := strings.Repeat("1", 40) + " " + strings.Repeat("0", 40) + " refs/heads/work-0123456789ab\x00report-status\n"
	body := fmt.Sprintf("%04x%s0000", len(line)+4, line)
	called := false
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		called = true
		if got, err := io.ReadAll(r.Body); err != nil || string(got) != body {
			t.Fatalf("bad forwarded body: %q %v", got, err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(body)))
	if !called || w.Code != 200 {
		t.Fatalf("forwarded %v, status %d: %s", called, w.Code, w.Body.String())
	}
}

// A push from a shallow clone sends "shallow <oid>" lines before its commands (sunrise-org/sunrise, 2026-11-20).
func TestForwardsShallowClonePush(t *testing.T) {
	target, _ := url.Parse("https://github.com")
	shallow := "shallow " + strings.Repeat("4", 40)
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/work\x00report-status\n"
	body := fmt.Sprintf("%04x%s%04x%s0000PACK", len(shallow)+4, shallow, len(line)+4, line)
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		if got, err := io.ReadAll(r.Body); err != nil || string(got) != body {
			t.Fatalf("bad forwarded body: %q %v", got, err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	// A shallow line after a command is not part of the protocol.
	late := fmt.Sprintf("%04x%s%04x%s0000PACK", len(line)+4, line, len(shallow)+4, shallow)
	w = httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", routeAccess(), ownOnly, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(late)))
	if w.Code != 400 {
		t.Fatalf("late shallow line: status %d", w.Code)
	}
}
