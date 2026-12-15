package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/agent"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/resident-labs/dyna/engine/prs"
)

// DYNA_TEST_GH=/path/to/gh go test ./engine/api -run TestPinnedGH
// The real CLI talks to the box agent and the authenticated engine socket. Only
// GitHub is fake. Use the same release as box/images/dyna-base/Containerfile.
func TestPinnedGH(t *testing.T) {
	binary := os.Getenv("DYNA_TEST_GH")
	if binary == "" {
		t.Skip("set DYNA_TEST_GH to the pinned GitHub CLI executable")
	}
	if out, err := exec.Command(binary, "--version").Output(); err != nil || !strings.HasPrefix(string(out), "gh version 2.107.0 ") {
		t.Fatalf("wrong gh version %s: %v", out, err)
	}
	root := t.TempDir()
	service := &githubWritesService{byRoom: map[contract.RoomID]contract.GitHubWrites{"room": {Repos: []contract.RepoName{"o/r"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues, contract.GitHubWritePulls, contract.GitHubWriteProjects, contract.GitHubWriteActions}}}}
	a := New(service, nil)
	writes := make(chan string, 32)
	var closed atomic.Bool
	base := transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer engine-only" || r.URL.Host != "api.github.com" || githubwrites.SessionFrom(r.Context()) != "session" {
			t.Error("wrong identity or destination")
		}
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if r.URL.Path != "/graphql" {
			if prs.IsVouched(r.Context()) {
				writes <- r.Method + " " + r.URL.Path
			}
			return reply(`{"id":12,"name":"run","workflow_id":1,"status":"completed","conclusion":"failure","head_branch":"topic","head_repository":{"full_name":"o/r"}}`)
		}
		var doc struct {
			Query     string
			Variables struct{ ID string }
		}
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			t.Error(err)
		}
		switch {
		case strings.Contains(doc.Query, "node(id:$id)"):
			kind := map[string]string{"PR": "PullRequest", "I": "Issue", "C": "IssueComment", "R": "Repository", "P": "ProjectV2", "IT": "ProjectV2Item", "L": "Label"}[doc.Variables.ID]
			return reply(fmt.Sprintf(`{"data":{"node":{"__typename":%q,"number":7,"nameWithOwner":"o/r","repository":{"nameWithOwner":"o/r"},"owner":{"login":"o"},"project":{"owner":{"login":"o"}},"content":{"__typename":"Issue","repository":{"nameWithOwner":"o/r"}}}}}`, kind))
		case prs.IsVouched(r.Context()):
			_, rest, _ := strings.Cut(doc.Query, "{")
			field, _, _ := strings.Cut(rest, "(")
			field = strings.TrimSpace(field)
			writes <- field
			payload := map[string]string{
				"addComment":                    `{"commentEdge":{"node":{"url":"https://github.com/o/r/issues/7#comment"}}}`,
				"updateIssueComment":            `{"issueComment":{"url":"https://github.com/o/r/issues/7#comment"}}`,
				"createIssue":                   `{"issue":{"id":"I","url":"https://github.com/o/r/issues/7"}}`,
				"addProjectV2ItemById":          `{"item":{"id":"IT"}}`,
				"updateProjectV2ItemFieldValue": `{"projectV2Item":{"id":"IT"}}`,
			}[field]
			if payload == "" {
				payload = `{}`
			}
			return reply(fmt.Sprintf(`{"data":{%q:%s}}`, field, payload))
		case strings.Contains(doc.Query, "__type("):
			return reply(`{"data":{}}`)
		case strings.Contains(doc.Query, "RepositoryReleaseList"):
			return reply(`{"data":{"repository":{"releases":{"nodes":[]}}}}`)
		case strings.Contains(doc.Query, "PullRequestStatusChecks"):
			return reply(`{"data":{"node":{"statusCheckRollup":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"CheckRun","name":"CI","status":"COMPLETED","conclusion":"SUCCESS"}]}}}}]}}}}`)
		case strings.Contains(doc.Query, "UserOrgOwner"):
			return reply(`{"data":{"user":null,"organization":{"id":"O","login":"o"}},"errors":[{"type":"NOT_FOUND","path":["user"],"message":"Could not resolve to a User with the login of o."}]}`)
		case strings.Contains(doc.Query, "OrgProject"):
			return reply(`{"data":{"organization":{"projectV2":{"id":"P","number":1}}}}`)
		case strings.Contains(doc.Query, "GetIssueOrPullRequest"):
			return reply(`{"data":{"resource":{"__typename":"Issue","id":"I"}}}`)
		case strings.Contains(doc.Query, "IssueProjectItems"):
			return reply(`{"data":{"repository":{"issue":{"projectItems":{"nodes":[]}}}}}`)
		case strings.Contains(doc.Query, "PullRequestProjectItems"):
			return reply(`{"data":{"repository":{"pullRequest":{"projectItems":{"nodes":[]}}}}}`)
		case strings.Contains(doc.Query, "RepositoryLabelList"):
			return reply(`{"data":{"repository":{"labels":{"nodes":[{"id":"L","name":"red"}]}}}}`)
		default:
			state := "OPEN"
			if closed.Load() {
				state = "CLOSED"
			}
			return reply(fmt.Sprintf(`{"data":{"repository":{"id":"R","name":"r","owner":{"login":"o"},"hasIssuesEnabled":true,"issue":{"__typename":"Issue","id":"I","number":7,"state":%[1]q,"url":"https://github.com/o/r/issues/7","comments":{"nodes":[{"id":"C","viewerDidAuthor":true,"body":"old"}]}},"pullRequest":{"id":"PR","number":7,"state":%[1]q,"isDraft":true,"title":"title","url":"https://github.com/o/r/pull/7"}}}}`, state))
		}
	})
	client := &prs.Client{Endpoint: &url.URL{Scheme: "https", Host: "api.github.com"}, Now: time.Now}
	guard := githubwrites.Guard{API: client.Endpoint, Base: client.Reads(base), Owns: func(_ context.Context, repo contract.RepoName, n int) (bool, error) {
		return repo == "o/r" && n == 7, nil
	}, CanPush: func(_ context.Context, repo contract.RepoName, branch string) (bool, error) {
		return repo == "o/r" && branch == "topic", nil
	}}
	a.SetGHRoute(func(room contract.RoomID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { guard.ServeCLI(w, r, "engine-only", room) })
	})
	sockets := NewSockets(a, root, 0, nil)
	defer sockets.Close()
	if err := sockets.AddBox("b", "session", "room"); err != nil {
		t.Fatal(err)
	}
	box := agent.NewClient(filepath.Join(root, "boxes", "b.sock"))
	run := func(dir, command, want string, deny bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, strings.Fields(command)...)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "GH_CONFIG_DIR=" + dir, "GH_REPO=o/r", "GH_NO_UPDATE_NOTIFIER=1"}
		out, err := cmd.CombinedOutput()
		if (err != nil) != deny || (deny && !strings.Contains(string(out), "403")) {
			t.Errorf("gh %s: %v %s", command, err, out)
		}
		got := ""
		select {
		case got = <-writes:
		default:
		}
		if got != want {
			t.Errorf("gh %s sent %q, want %q", command, got, want)
		}
	}
	session, err := box.GHSocket(t.Context(), root, contract.GHPath)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := box.GHSocket(t.Context(), root, contract.GHReadPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ command, write string }{
		{"api repos/o/r", ""}, {"issue list", ""}, {"pr list", ""}, {"issue view 7", ""}, {"pr view 7", ""}, {"pr diff 7", ""},
		{"pr checks 7", ""}, {"search issues --repo o/r", ""}, {"release list", ""}, {"run list", ""}, {"workflow list", ""},
		{"issue comment 7 --body a", "addComment"}, {"pr comment 7 --body a", "addComment"}, {"issue comment 7 --edit-last --body a", "updateIssueComment"},
		{"issue create --title a --body b", "createIssue"}, {"issue edit 7 --title a --body b", "updateIssue"}, {"issue edit 7 --add-label red", "addLabelsToLabelable"},
		{"issue close 7", "closeIssue"}, {"issue reopen 7", "reopenIssue"},
		{"pr edit 7 --title a --body b", "updatePullRequest"}, {"pr ready 7", "markPullRequestReadyForReview"}, {"pr close 7", "closePullRequest"}, {"pr reopen 7", "reopenPullRequest"},
		{"pr review 7 --comment --body a", "addPullRequestReview"}, {"pr review 7 --request-changes --body b", "addPullRequestReview"},
		{"run rerun 12", "POST /repos/o/r/actions/runs/12/rerun"}, {"label create red -c ff0000", "POST /repos/o/r/labels"}, {"label edit red -c ff00ff", "PATCH /repos/o/r/labels/red"},
		{"project item-add 1 --owner o --url https://github.com/o/r/issues/7", "addProjectV2ItemById"}, {"project item-edit --id IT --project-id P --field-id F --text a", "updateProjectV2ItemFieldValue"},
	} {
		closed.Store(strings.Contains(test.command, "reopen"))
		run(session, test.command, test.write, false)
	}
	run(worker, "pr view 7 --json number,title", "", false)
	run(worker, "pr comment 7 --body blocked", "", true)
	run(session, "pr review 7 --approve", "", true)
	run(session, "api user/emails", "", true)
}
