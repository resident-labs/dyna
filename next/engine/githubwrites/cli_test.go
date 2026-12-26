package githubwrites

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func cliCall(g *Guard, grant contract.GitHubWrites, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer box")
	r.Header.Set("Cookie", "private")
	r.Header.Set("GraphQL-Features", "unreviewed")
	r.Header.Set("X-HTTP-Method-Override", "DELETE")
	r.Header.Set("Accept", "application/vnd.github+json")
	w := httptest.NewRecorder()
	g.ServeCLI(w, r.WithContext(WithAllowed(WithSession(r.Context(), "session"), grant)), "engine-token", "room")
	return w
}

func TestCLIReadPolicy(t *testing.T) {
	g, up := newGuard()
	allowed := []string{
		"/user", "/users/alice", "/user/starred", "/orgs/o", "/orgs/o/teams/t/members", "/orgs/o/projectsV2/3/items/4", "/users/u/projectsV2/3/fields",
		"/gists/ab12", "/notifications/threads/2", "/search/issues?q=repo%3Ao%2Fr&page=2", "/advisories/GHSA-abcd", "/orgs/o/security-advisories",
		"/repos/o/r", "/repos/o/r/issues?state=open", "/repos/o/r/issues/7/comments", "/repos/o/r/issues/comments/1", "/repos/o/r/pulls/7/files",
		"/repos/o/r/pulls/7/reviews/2/comments", "/repos/o/r/commits/abc/check-runs", "/repos/o/r/branches", "/repos/o/r/tags", "/repos/o/r/releases/latest",
		"/repos/o/r/git/trees/main?recursive=1", "/repos/o/r/git/blobs/abc", "/repos/o/r/git/ref/heads/topic", "/repos/o/r/contents/src/test.go?ref=main",
		"/repos/o/r/actions/runs/4/jobs", "/repos/o/r/actions/jobs/1/logs", "/repos/o/r/actions/workflows/test.yml/runs", "/repos/o/r/check-runs/7/annotations",
		"/repos/o/r/statuses/main", "/repos/o/r/labels/help%20wanted", "/repos/o/r/milestones/7", "/repos/o/r/collaborators", "/repos/o/r/rulesets/9",
		"/enterprises/e/properties/schema", "/enterprises/e/rulesets", "/enterprises/e/rulesets/7", "/search/issues?q=topic&search_type=semantic",
		"/repos/o/r/issues/7/dependencies/blocked_by", "/repos/o/r/issues/7/dependencies/blocking", "/repos/o/r/issues/7/sub_issues",
		"/repos/o/r/issues/7/semantically_similar?threshold=0.6", "/repos/o/r/issue-types", "/orgs/o/issue-types", "/repos/o/r/notifications?all=true",
		"/repos/o/r/properties/values", "/orgs/o/properties/schema", "/orgs/o/rulesets", "/orgs/o/rulesets/7", "/repos/o/r/rulesets?includes_parents=false",
		"/orgs/o/rulesets/rule-suites?repository_name=r&time_period=day&actor_name=u&rule_suite_result=pass&evaluate_status=all",
		"/orgs/o/rulesets/rule-suites/7", "/repos/o/r/rulesets/rule-suites?ref=main", "/repos/o/r/rulesets/rule-suites/7", "/repos/o/r/rules/branches/main",
		"/advisories?cwes=CWE-1&modified=2025-01-01", "/orgs/o/projectsV2/3/items?fields=1,2", "/users/u/projectsV2/3/items/7?fields=1",
		"/repos/o/r/actions/runs/4/timing", "/repos/o/r/actions/runs/4/artifacts", "/repos/o/r/actions/artifacts/1/zip",
		"/repos/o/r/code-scanning/alerts/1", "/repos/o/r/dependabot/alerts", "/repos/o/r/secret-scanning/alerts", "/repos/o/r/code-quality/findings/7",
	}
	denied := []string{
		"/", "/graphql", "/authorizations", "/app", "/applications/1", "/enterprises/o",
		"/enterprises/e/settings/billing", "/enterprises/e/rulesets/rule-suites", "/enterprises/e/rulesets/7/history", "/enterprises/e/properties/values", "/enterprises/e/audit-log",
		"/user/emails", "/user/keys", "/user/ssh_signing_keys", "/user/gpg_keys", "/user/codespaces",
		"/user/installations", "/user/migrations", "/users/u/keys", "/user?access_token=box", "/repos/o/r?callback=foo",
		"/repos/o/r//issues", "/repos/o/r/contents/../secrets", "/repos/o/r/contents/%2e%2e/hooks", "/repos/o/r/issues%2f7",
		"/repos/o/r/branches/main/protection", "/repos/o/r/issues/1/unknown", "/orgs/o/audit-log", "/orgs/o/settings/billing/actions",
		"/repos/o/r/actions/artifacts/1/tar", "/repos/o/r/actions/workflows/12/timing", "/repos/o/r/actions/runs/12/usage",
		"/repos/o/r/rulesets/rule-suites/7/foo", "/orgs/o/properties/values", "/orgs/o/rulesets/access", "/orgs/o/rules/branches/main",
		"/repos/o/r/rules/branches/../main", "/repos/o/r/notifications/threads/3", "/repos/o/r/issues/1/semantically_similar/2",
		"/orgs/o/billing", "/orgs/o/credential-authorizations",
	}
	for _, area := range []string{"secrets", "variables", "hooks", "keys", "invitations", "actions/secrets", "actions/variables", "actions/permissions", "codespaces/secrets", "installations", "settings", "tokens", "environments", "unknown"} {
		denied = append(denied, "/repos/o/r/"+area, "/orgs/o/"+area)
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range allowed {
			urlPath, _, _ := strings.Cut(path, "?")
			up.reads[urlPath] = `{}`
			if w := cliCall(g, contract.GitHubWrites{}, method, path, ""); w.Code != 200 {
				t.Errorf("%s %s: %d %s", method, path, w.Code, w.Body)
			}
		}
		before := len(up.sent)
		for _, path := range denied {
			if w := cliCall(g, grantOf("o/r", everyGroup...), method, path, ""); w.Code != 403 {
				t.Errorf("%s %s: %d", method, path, w.Code)
			}
		}
		if len(up.sent) != before {
			t.Fatalf("private reads reached GitHub: %v", up.sent[before:])
		}
	}
}

// Run the guide's actual GraphQL reads through the policy without a write grant.
func TestCLIGuideReads(t *testing.T) {
	guide, err := os.ReadFile("../../docs/github-cli.md")
	if err != nil {
		t.Fatal(err)
	}
	reads, _, _ := strings.Cut(string(guide), "## Writes")
	queries := regexp.MustCompile(`-f query='([^']+)'`).FindAllStringSubmatch(reads, -1)
	if len(queries) < 7 {
		t.Fatalf("found only %d GraphQL examples", len(queries))
	}
	g, _ := newGuard()
	for _, q := range queries {
		body, _ := json.Marshal(map[string]string{"query": q[1]})
		if w := cliCall(g, contract.GitHubWrites{}, "POST", "/graphql", string(body)); w.Code != 200 {
			t.Errorf("%s: %d %s", q[1], w.Code, w.Body)
		}
	}
}

func TestCLIQueriesAndMutationPayloads(t *testing.T) {
	g, up := newGuard()
	grant := grantOf("acme/app", everyGroup...)
	send := func(q string, want int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"query": q, "variables": map[string]any{"i": map[string]string{"subjectId": "I_ok", "body": "a"}}})
		w := cliCall(g, grant, "POST", "/graphql", string(body))
		if w.Code != want {
			t.Errorf("%s: %d %s", q, w.Code, w.Body)
		}
	}
	send(`query{viewer{login} repository(owner:"acme",name:"app"){issue(number:1){title} pullRequest(number:2){number} discussions(first:2){nodes{url}}}}`, 200)
	send(`fragment P on ProjectV2 { title } query { organization(login:"o"){projectV2(number:3){...P}} }`, 200)
	send(`query{repository(owner:"o",name:"r"){defaultBranchRef{branchProtectionRule{requiresStrictStatusChecks}}}}`, 200)
	before := len(up.sent)
	send(`query{node(id:"n"){... on ProjectV2StatusUpdate{creator{login email}}}}`, 403)
	send(`query{node(id:"n"){... on ProjectV2View{configuration{visibleFields(first:1){nodes{...on PublicKey{key}}}}}}}`, 403)
	send(`query{repository(owner:"o",name:"r"){defaultBranchRef{branchProtectionRule{id}}}}`, 403)
	send(`query{repository(owner:"o",name:"r"){defaultBranchRef{branchProtectionRule{requiresStrictStatusChecks createdAt}}}}`, 403)
	for _, field := range []string{"auditLog", "email", "emails", "publicKeys", "sshSigningKeys", "gpgKeys", "ipAllowListEntries", "samlIdentityProvider", "enterprise", "privateEmails", "unknownFutureField"} {
		send(`query { viewer { login: `+field+` } }`, 403)
	}
	send(`query{node(id:"1"){... on PublicKey{key}}}`, 403)
	send(`query{node(id:"1"){...E}} fragment E on Enterprise{name}`, 403)
	send(`query{viewer{...F}} fragment F on User{safe:email}`, 403)
	send(`query{viewer{... on User{email}}}`, 403)
	send(`query A{viewer{login}} query B{viewer{email}}`, 403)
	send(`mutation($i:AddCommentInput!){addComment(input:$i){commentEdge{node{author{...on User{email}}}}}}`, 403)
	if len(up.sent) != before {
		t.Fatalf("private selections reached GitHub: %v", up.sent[before:])
	}
}

func TestCLIMutations(t *testing.T) {
	g, up := newGuard()
	up.nodes["C_ok"] = `{"__typename":"IssueComment","repository":{"nameWithOwner":"acme/app"}}`
	up.nodes["C_other"] = `{"__typename":"IssueComment","repository":{"nameWithOwner":"acme/secret"}}`
	up.nodes["C_pr"] = `{"__typename":"IssueComment","repository":{"nameWithOwner":"acme/app"},"pullRequest":{"id":"PR_ok"}}`
	for _, tc := range []struct {
		group        contract.GitHubWriteGroup
		field, input string
		status       int
	}{
		{issues, "addComment", `{"subjectId":"I_ok","body":"ok"}`, 200},
		{pulls, "addComment", `{"subjectId":"PR_ok","body":"ok"}`, 200},
		{issues, "addComment", `{"subjectId":"PR_ok","body":"ok"}`, 403},
		{pulls, "addComment", `{"subjectId":"PR_other","body":"no"}`, 403},
		{issues, "addComment", `{"subjectId":"R_ok","body":"no"}`, 403},
		{issues, "updateIssueComment", `{"id":"C_ok","body":"ok"}`, 200},
		{issues, "updateIssueComment", `{"id":"C_other","body":"no"}`, 403},
		{pulls, "updateIssueComment", `{"id":"C_pr","body":"ok"}`, 200},
		{pulls, "updateIssueComment", `{"id":"C_ok","body":"no"}`, 403},
		{issues, "updateIssue", `{"id":"I_ok","title":"ok"}`, 200},
		{issues, "updateIssue", `{"id":"PR_ok","title":"no"}`, 403},
		{issues, "updateIssue", `{"id":"I_ok","state":"CLOSED"}`, 403},
		{issues, "addLabelsToLabelable", `{"labelableId":"I_ok","labelIds":["L_other"]}`, 403},
		{pulls, "addPullRequestReview", `{"pullRequestId":"PR_ok","event":"APPROVE"}`, 403},
		{pulls, "closePullRequest", `{"pullRequestId":"PR_ok"}`, 403},
		{pulls, "mergePullRequest", `{"pullRequestId":"PR_ok"}`, 403},
		{pulls, "createPullRequest", `{"repositoryId":"R_ok"}`, 403},
		{pulls, "deleteRef", `{"refId":"R_ok"}`, 403},
	} {
		body := fmt.Sprintf(`{"query":"mutation($i:Input!){%s(input:$i){clientMutationId}}","variables":{"i":%s}}`, tc.field, tc.input)
		w := cliCall(g, grantOf("acme/app", tc.group), "POST", "/graphql", body)
		if w.Code != tc.status {
			t.Errorf("%s %s got %d %s", tc.field, tc.input, w.Code, w.Body)
		}
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/repos/acme/app/labels", `{"name":"red","color":"ff0000"}`, 200},
		{"PATCH", "/repos/acme/app/labels/help%20wanted", `{"new_name":"red"}`, 200},
		{"PATCH", "/repos/acme/app/labels/red", `{"default":true}`, 403},
		{"DELETE", "/repos/acme/app/labels/red", `{}`, 403},
		{"POST", "/repos/acme/other/labels", `{"name":"red"}`, 403},
		{"POST", "/repos/acme/app/pulls", `{}`, 403}, {"PUT", "/repos/acme/app/pulls/7/merge", `{}`, 403},
		{"POST", "/repos/acme/app/merges", `{}`, 403}, {"POST", "/repos/acme/app/git/refs", `{}`, 403},
		{"POST", "/repos/acme/app/pulls/7/reviews", `{"event":"APPROVE"}`, 403},
	} {
		w := cliCall(g, grantOf("acme/app", everyGroup...), tc.method, tc.path, tc.body)
		if w.Code != tc.status {
			t.Errorf("%s %s got %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
}

// The query is what gh pr merge sends first, so its refusal is the one an agent reads.
func TestCLIMergeSaysWhoCanMerge(t *testing.T) {
	g, _ := newGuard()
	w := cliCall(g, grantOf("acme/app", everyGroup...), "POST", "/graphql", `{"query":"query{repository(owner:\"acme\",name:\"app\"){pullRequest(number:7){id isInMergeQueue}}}"}`)
	var refused struct{ Message, Reason string }
	if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil {
		t.Fatal(err)
	}
	if w.Code != 403 || refused.Reason != string(contract.GitHubWriteMerge) || !strings.Contains(refused.Message, "council member") || strings.Contains(refused.Message, "githubWrites") {
		t.Fatalf("got %d %+v", w.Code, refused)
	}
}

func TestCLIUpstreamBoundary(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer engine-token" || r.Header.Get("Cookie") != "" || r.Header.Get("X-HTTP-Method-Override") != "" || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Error("wrong outbound headers")
		}
		if data, _ := io.ReadAll(r.Body); len(data) != 0 {
			t.Error("forwarded GET body")
		}
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("X-OAuth-Scopes", "private")
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"login":"octo","email":"private","plan":{"name":"private"},"two_factor_authentication":true}`)
			return
		}
		http.Redirect(w, r, "https://example.invalid/?token=engine-token", 302)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	g := &Guard{Base: http.DefaultTransport, API: endpoint}
	for _, path := range []string{"/user", "/repos/o/r"} {
		w := cliCall(g, contract.GitHubWrites{}, "GET", "https://box.invalid"+path, `{"_method":"DELETE"}`)
		if path == "/user" && strings.TrimSpace(w.Body.String()) != `{"login":"octo"}` {
			t.Errorf("private profile: %s", w.Body)
		}
		if path != "/user" && (w.Code != 502 || strings.Contains(w.Body.String(), "engine-token")) {
			t.Errorf("redirect: %d %s", w.Code, w.Body)
		}
		for _, key := range []string{"Location", "Set-Cookie", "X-OAuth-Scopes"} {
			if w.Header().Get(key) != "" {
				t.Errorf("forwarded %s", key)
			}
		}
	}
	if hits := hits.Load(); hits != 2 {
		t.Errorf("upstream calls = %d", hits)
	}
}

func TestCLICheckedJSONIsWhatGoesUpstream(t *testing.T) {
	g, _ := newGuard()
	g.Base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"query":"{viewer{login}}"}` {
			t.Fatalf("ambiguous JSON sent upstream: %s %v", body, err)
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	w := cliCall(g, contract.GitHubWrites{}, "POST", "/graphql", `{"query":"{viewer{email}}","query":"{viewer{login}}"}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	for _, body := range []string{`{"query":"{viewer{login}}"}{}`, `[{"query":"{viewer{login}}"}]`, `{"query":"{viewer{login}}","extensions":{}}`} {
		if w := cliCall(g, contract.GitHubWrites{}, "POST", "/graphql", body); w.Code != 403 {
			t.Errorf("accepted ambiguous body %s", body)
		}
	}
}

func TestCLIReadParameters(t *testing.T) {
	g, _ := newGuard()
	for _, tc := range []struct{ path, upstream, query, features string }{
		{"/repos/o/r/rules/branches/topic/a", "/repos/o/r/rules/branches/topic%2Fa", "", ""},
		{"/graphql", "/graphql", `{viewer{login}}`, ""},
		{"/graphql", "/graphql", `{node(id:"n"){...on ProjectV2Field{isIssueField issueField{...on IssueFieldText{id}}}}}`, "issue_fields, repo_issue_fields"},
		{"/graphql", "/graphql", `query{organization(login:"o"){...F}} fragment F on Organization{issueFields(first:5){nodes{__typename}}}`, "issue_fields, repo_issue_fields"},
		{"/graphql", "/graphql", `{node(id:"n"){...on Issue{issueFieldValues(first:1){nodes{__typename}}}}}`, "issue_fields, repo_issue_fields"},
	} {
		g.Base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.EscapedPath() != tc.upstream || r.Header.Get("GraphQL-Features") != tc.features {
				t.Errorf("unexpected path or features for %s %s: %s %q", tc.path, tc.query, r.URL, r.Header.Get("GraphQL-Features"))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		method := "GET"
		if tc.query != "" {
			method = "POST"
		}
		w := cliCall(g, contract.GitHubWrites{}, method, tc.path, fmt.Sprintf(`{"query":%q}`, tc.query))
		if w.Code != 200 {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
	}
}

func TestCLIActionDownloadBoundary(t *testing.T) {
	const logPath = "/repos/o/r/actions/runs/12/attempts/2/logs"
	const signed = "https://productionresults.blob.core.windows.net/run.zip?sig=private"
	for _, tc := range []struct {
		name, path, location string
		blobStatus, want     int
	}{
		{"artifact", "/repos/o/r/actions/artifacts/12/zip", signed, 200, 200},
		{"artifact metadata", "/repos/o/r/actions/runs/12/artifacts", signed, 0, 502},
		{"artifact host", "/repos/o/r/actions/artifacts/12/zip", "https://example.invalid/artifact.zip?sig=private", 0, 502},
		{"run attempt", logPath, signed, 200, 200},
		{"job", "/repos/o/r/actions/jobs/7/logs", "https://pipelines.actions.githubusercontent.com/logs?signature=private", 200, 200},
		{"not logs", "/repos/o/r/actions/runs/12", signed, 0, 502},
		{"not an API log", "/repos/o/r/contents/actions/jobs/7/logs", signed, 0, 502},
		{"unsigned", logPath, "https://productionresults.blob.core.windows.net/run.zip", 0, 502},
		{"http", logPath, "http://productionresults.blob.core.windows.net/log?sig=private", 0, 502},
		{"other host", logPath, "https://example.invalid/log?sig=private", 0, 502},
		{"host suffix", logPath, "https://productionresults.blob.core.windows.net.example.invalid/log?sig=private", 0, 502},
		{"userinfo", logPath, "https://user@productionresults.blob.core.windows.net/log?sig=private", 0, 502},
		{"unexpected port", logPath, "https://productionresults.blob.core.windows.net:8888/log?sig=private", 0, 502},
		{"second redirect", logPath, signed, 302, 502},
		{"storage denial", logPath, signed, 403, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := newGuard()
			calls := 0
			g.Base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if r.Header.Get("Authorization") != "Bearer engine-token" || r.URL.Host != "api.github.com" {
						t.Fatal("request to wrong API identity")
					}
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {tc.location}}, Body: http.NoBody}, nil
				}
				if calls != 2 || tc.blobStatus == 0 || r.URL.String() != tc.location || r.Method != "GET" || len(r.Header) != 0 {
					t.Fatal("unexpected redirect or forwarded headers")
				}
				body := "private storage error"
				if tc.blobStatus == 200 {
					body = "log data"
				}
				return &http.Response{StatusCode: tc.blobStatus, Header: http.Header{"Location": {signed}, "Link": {signed}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			w := cliCall(g, contract.GitHubWrites{}, "GET", tc.path, "")
			if w.Code != tc.want || (tc.want == 200 && w.Body.String() != "log data") || strings.Contains(w.Body.String(), "private") || strings.Contains(fmt.Sprint(w.Header()), "private") {
				t.Errorf("log response: %d %s %v", w.Code, w.Body, w.Header())
			}
		})
	}
}
