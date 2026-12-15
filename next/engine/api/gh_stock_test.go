package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	// The real origin deliberately names the local git proxy, not github.com.
	// Give gh an explicit repo where the command needs one, never a global GH_REPO.
	for _, args := range [][]string{{"init", "-q", "-b", "topic"}, {"remote", "add", "origin", "http://127.0.0.1:7781/git/o/r.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	logs := stockLogServer(t)
	defer logs.Close()
	logTarget, _ := url.Parse(logs.URL)
	service := &githubWritesService{byRoom: map[contract.RoomID]contract.GitHubWrites{"room": {Repos: []contract.RepoName{"o/r"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues, contract.GitHubWritePulls, contract.GitHubWriteProjects, contract.GitHubWriteActions}}}}
	a := New(service, nil)
	writes := make(chan string, 32)
	var closed atomic.Bool
	base := transportFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/logs") || strings.HasSuffix(r.URL.Path, "/zip") || r.URL.Host == "productionresults.blob.core.windows.net" {
			// Keep real HTTP responses (including Location and the ZIP) local to the fixture.
			req := r.Clone(r.Context())
			req.Host = r.URL.Host
			req.URL.Scheme, req.URL.Host = logTarget.Scheme, logTarget.Host
			return logs.Client().Transport.RoundTrip(req)
		}
		if r.Header.Get("Authorization") != "Bearer engine-only" || r.URL.Host != "api.github.com" || githubwrites.SessionFrom(r.Context()) != "session" {
			t.Error("wrong identity or destination")
		}
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if r.URL.Path != "/graphql" {
			switch r.URL.Path {
			case "/repos/o/r/actions/runs/12/artifacts":
				return reply(`{"total_count":1,"artifacts":[{"id":51,"name":"results","archive_download_url":"https://api.github.com/repos/o/r/actions/artifacts/51/zip","expired":false}]}`)
			case "/repos/o/r/actions/runs/12/jobs":
				return reply(`{"total_count":2,"jobs":[{"id":41,"name":"build","status":"completed","conclusion":"failure","steps":[{"number":1,"name":"set up","conclusion":"success"},{"number":2,"name":"compile","conclusion":"failure"}]},{"id":42,"name":"test","status":"completed","conclusion":"failure"}]}`)
			case "/search/issues":
				if r.URL.Query().Get("advanced_search") != "true" {
					t.Error("search did not use advanced_search")
				}
				return reply(`{"total_count":0,"items":[]}`)
			case "/repos/o/r/actions/workflows/12/dispatches":
				var dispatch struct {
					Ref     string
					Details bool `json:"return_run_details"`
				}
				if err := json.NewDecoder(r.Body).Decode(&dispatch); err != nil || dispatch.Ref != "refs/heads/topic" || !dispatch.Details {
					t.Errorf("unexpected dispatch %+v: %v", dispatch, err)
				}
			}
			if prs.IsVouched(r.Context()) {
				writes <- r.Method + " " + r.URL.Path
			}
			return reply(`{"id":12,"name":"run","workflow_id":1,"status":"completed","conclusion":"failure","jobs_url":"https://api.github.com/repos/o/r/actions/runs/12/jobs","head_branch":"topic","head_repository":{"full_name":"o/r"}}`)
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
			kind := map[string]string{"PR": "PullRequest", "I": "Issue", "C": "IssueComment", "R": "Repository", "P": "ProjectV2", "IT": "ProjectV2Item", "L": "Label", "T": "PullRequestReviewThread", "REV": "PullRequestReview"}[doc.Variables.ID]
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
		case strings.Contains(doc.Query, "issueFields("):
			if r.Header.Get("GraphQL-Features") != "issue_fields, repo_issue_fields" {
				t.Error("missing issue-field flags")
			}
			return reply(`{"data":{"repository":{"issueFields":{"nodes":[{"name":"Cost"}]}}}}`)
		case strings.Contains(doc.Query, "statusUpdates(") && strings.Contains(doc.Query, "views("):
			return reply(`{"data":{"organization":{"projectV2":{"views":{"nodes":[{"layout":"TABLE_LAYOUT"}]},"statusUpdates":{"nodes":[{"body":"on track"}]}}}}}`)
		case strings.Contains(doc.Query, "PullRequest_fields2"):
			return reply(`{"data":{"WorkflowRun":{"fields":[{"name":"event"},{"name":"workflow"}]}}}`)
		case strings.Contains(doc.Query, "PullRequest_fields"):
			return reply(`{"data":{"PullRequest":{"fields":[{"name":"mergeStateStatus"},{"name":"reviewDecision"}]},"StatusCheckRollupContextConnection":{"fields":[{"name":"checkRunCount"},{"name":"statusContextCount"},{"name":"checkRunCountsByState"},{"name":"statusContextCountsByState"}]}}}`)
		case strings.Contains(doc.Query, "Release_fields"):
			return reply(`{"data":{"Release":{"fields":[{"name":"immutable"},{"name":"isLatest"}]}}}`)
		case strings.Contains(doc.Query, "SearchType_enumValues"):
			return reply(`{"data":{"SearchType":{"enumValues":[{"name":"ISSUE"},{"name":"ISSUE_ADVANCED"},{"name":"REPOSITORY"}]}}}`)
		case strings.Contains(doc.Query, "__type("):
			t.Errorf("unexpected gh capability probe: %s", doc.Query)
			return reply(`{"data":{}}`)
		case strings.Contains(doc.Query, "RepositoryReleaseList"):
			if !strings.Contains(doc.Query, "immutable") {
				t.Error("release list did not request immutable")
			}
			return reply(`{"data":{"repository":{"releases":{"nodes":[]}}}}`)
		case strings.Contains(doc.Query, "PullRequestStatusChecks"):
			if !strings.Contains(doc.Query, "event") {
				t.Error("pr checks did not request event")
			}
			return reply(`{"data":{"node":{"statusCheckRollup":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"CheckRun","name":"CI","status":"COMPLETED","conclusion":"SUCCESS"}]}}}}]}}}}`)
		case strings.Contains(doc.Query, "query PullRequestStatus("):
			if !strings.Contains(doc.Query, "requiresStrictStatusChecks") || !strings.Contains(doc.Query, "checkRunCountsByState") {
				t.Errorf("pr status did not load check counts and policy: %s", doc.Query)
			}
			return reply(`{"data":{"repository":{"defaultBranchRef":{"name":"main"},"pullRequests":{"edges":[]}},"viewerCreated":{"edges":[]},"reviewRequested":{"edges":[]}}}`)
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
	run := func(dir, command, want string, deny bool) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		flags, query, hasQuery := strings.Cut(command, " query=")
		args := strings.Fields(flags)
		if hasQuery {
			args = append(args, "query="+query)
		}
		switch args[0] {
		case "pr", "issue", "release", "workflow", "run", "label":
			args = append(args, "-R", "o/r")
		}
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "GH_CONFIG_DIR=" + dir, "GH_NO_UPDATE_NOTIFIER=1"}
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
		return string(out)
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
		{"pr checks 7", ""}, {"pr status", ""}, {"search issues --repo o/r", ""}, {"release list", ""}, {"run list", ""}, {"workflow list", ""},
		{"issue comment 7 --body a", "addComment"}, {"pr comment 7 --body a", "addComment"}, {"issue comment 7 --edit-last --body a", "updateIssueComment"},
		{"issue create --title a --body b", "createIssue"}, {"issue edit 7 --title a --body b", "updateIssue"}, {"issue edit 7 --add-label red", "addLabelsToLabelable"},
		{"issue close 7", "closeIssue"}, {"issue reopen 7", "reopenIssue"},
		{"pr edit 7 --title a --body b", "updatePullRequest"}, {"pr ready 7", "markPullRequestReadyForReview"}, {"pr close 7", "closePullRequest"}, {"pr reopen 7", "reopenPullRequest"},
		{"pr review 7 --comment --body a", "addPullRequestReview"}, {"pr review 7 --request-changes --body b", "addPullRequestReview"},
		{`api graphql -f input[threadId]=T -f query=mutation($input:ResolveReviewThreadInput!){resolveReviewThread(input:$input){thread{id isResolved}}}`, "resolveReviewThread"},
		{`api graphql -f input[pullRequestReviewId]=REV -f input[event]=COMMENT -f query=mutation($input:SubmitPullRequestReviewInput!){submitPullRequestReview(input:$input){pullRequestReview{id}}}`, "submitPullRequestReview"},
		{"api repos/o/r/pulls/7/comments -f body=reply -F in_reply_to=42", "POST /repos/o/r/pulls/7/comments"},
		{"workflow run ci.yml --ref topic", "POST /repos/o/r/actions/workflows/12/dispatches"},
		{"run rerun 12", "POST /repos/o/r/actions/runs/12/rerun"}, {"run rerun 12 --failed", "POST /repos/o/r/actions/runs/12/rerun-failed-jobs"},
		{"run cancel 12", "POST /repos/o/r/actions/runs/12/cancel"}, {"label create red -c ff0000", "POST /repos/o/r/labels"}, {"label edit red -c ff00ff", "PATCH /repos/o/r/labels/red"},
		{"project item-add 1 --owner o --url https://github.com/o/r/issues/7", "addProjectV2ItemById"}, {"project item-edit --id IT --project-id P --field-id F --text a", "updateProjectV2ItemFieldValue"},
	} {
		closed.Store(strings.Contains(test.command, "reopen"))
		run(session, test.command, test.write, false)
	}
	for _, command := range []string{
		"api repos/o/r/issues/7/semantically_similar --method GET -f threshold=0.8",
		"api orgs/o/projectsV2/3/items --method GET -f fields=1,2",
		"api repos/o/r/rules/branches/topic/a", "api orgs/o/rulesets/rule-suites/1", "api orgs/o/properties/schema",
		"api repos/o/r/actions/runs/12/timing", "api repos/o/r/notifications", "api repos/o/r/issue-types",
	} {
		run(worker, command, "", false)
	}
	fields := run(worker, `api graphql -f query={repository(owner:"o",name:"r"){issueFields(first:10){nodes{... on IssueFieldNumber{name fullDatabaseId}}}}}`, "", false)
	if !strings.Contains(fields, "Cost") {
		t.Errorf("missing issue fields: %s", fields)
	}
	project := run(worker, `api graphql -f query={organization(login:"o"){projectV2(number:3){statusUpdates(first:5){nodes{id body targetDate creator{login}}} views(first:5){nodes{name layout filter configuration{visibleFields(first:10){nodes{... on ProjectV2Field{databaseId}}}}}}}}}`, "", false)
	if !strings.Contains(project, "on track") || !strings.Contains(project, "TABLE_LAYOUT") {
		t.Errorf("missing project metadata: %s", project)
	}
	run(worker, "run download 12 --name results --dir artifact", "", false)
	if data, err := os.ReadFile(filepath.Join(root, "artifact/build/2_compile.txt")); err != nil || string(data) != "compile error\n" {
		t.Errorf("downloaded artifact: %q %v", data, err)
	}
	out := run(worker, "run view 12 --log-failed", "", false)
	if !strings.Contains(out, "compile error") || !strings.Contains(out, "test failure") || strings.Contains(out, "successful setup") || strings.Contains(out, "private-signature") {
		t.Errorf("unexpected failed-job logs: %q", out)
	}
	run(session, "workflow run ci.yml --ref main", "", true)
	run(worker, "pr view 7 --json number,title", "", false)
	run(worker, "pr comment 7 --body blocked", "", true)
	run(session, "pr review 7 --approve", "", true)
	run(session, `api graphql -f input[pullRequestReviewId]=REV -f input[event]=APPROVE -f query=mutation($input:SubmitPullRequestReviewInput!){submitPullRequestReview(input:$input){pullRequestReview{id}}}`, "", true)
	run(session, "api user/emails", "", true)
}

// The ZIP has step logs for build but no log for the failed test job. gh
// must download the run archive, then fall back to the individual job log.
func stockLogServer(t *testing.T) *httptest.Server {
	t.Helper()
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for name, text := range map[string]string{"build/1_setup.txt": "successful setup\n", "build/2_compile.txt": "compile error\n"} {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "api.github.com" {
			if r.Header.Get("Authorization") != "Bearer engine-only" {
				t.Error("missing API credential")
			}
			file := map[string]string{"/repos/o/r/actions/runs/12/logs": "run.zip", "/repos/o/r/actions/jobs/42/logs": "job.txt", "/repos/o/r/actions/artifacts/51/zip": "artifact.zip"}[r.URL.Path]
			if file == "" {
				t.Errorf("unexpected log request %s", r.URL)
				w.WriteHeader(404)
				return
			}
			http.Redirect(w, r, "https://productionresults.blob.core.windows.net/logs/"+file+"?sig=private-signature", http.StatusFound)
			return
		}
		if r.Host != "productionresults.blob.core.windows.net" || r.URL.Query().Get("sig") != "private-signature" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			t.Error("wrong signed download or leaked credentials")
		}
		switch r.URL.Path {
		case "/logs/run.zip", "/logs/artifact.zip":
			_, _ = w.Write(data.Bytes())
		case "/logs/job.txt":
			fmt.Fprintln(w, "test failure")
		default:
			t.Errorf("unexpected blob path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
}
