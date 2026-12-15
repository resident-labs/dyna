//go:build linux

package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/engine/githubwrites"
)

// Use stock gh in a real box, with a local GitHub fixture behind the engine's
// read-only CLI policy. No external account or repository is needed.
func TestGitHubReadsInARealBox(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/owner/repo/branches" {
			t.Errorf("unexpected GitHub call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[{"name":"fixture-branch"}]`)
	}))
	defer upstream.Close()
	endpoint, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	guard := githubwrites.Guard{API: endpoint, Base: http.DefaultTransport}
	provider := &toolUpstream{github: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { guard.ServeCLI(w, r, "fixture", "room") }), tools: map[string][]crewTool{
		"task-reads": {{"bash", toolInput("command", "gh api repos/owner/repo/branches --jq '.[0].name'")}},
		"task-write": {{"bash", toolInput("command", "gh api -X POST repos/owner/repo/issues -f title=denied")}},
	}}
	b := newToolBox(t, boxProfiles{}, provider)
	b.start(t)
	if read := provider.lastOf(b.task(t, "task-reads")); read.IsError || !strings.Contains(read.Text, "fixture-branch") {
		t.Fatalf("gh read: %+v", read)
	}
	if write := provider.lastOf(b.task(t, "task-write")); !write.IsError || !strings.Contains(write.Text, "403") {
		t.Fatalf("gh write: %+v", write)
	}
}
