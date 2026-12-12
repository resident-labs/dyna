package git

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func pushTo(t *testing.T, rooms RoomRepositories, branch string) (string, bool) {
	t.Helper()
	target, _ := url.Parse("https://github.com")
	forwarded := false
	transport := roundTrip(func(*http.Request) (*http.Response, error) {
		forwarded = true
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/" + branch + "\x00report-status\n"
	body := fmt.Sprintf("%04x%s0000PACK", len(line)+4, line)
	w := httptest.NewRecorder()
	Handler(target, transport, "secret", "ses_1", "room", rooms, defaultMain).ServeHTTP(w, httptest.NewRequest("POST", "/git/owner/repo.git/git-receive-pack", strings.NewReader(body)))
	return w.Body.String(), forwarded
}

func TestARefusedPushSaysTheRule(t *testing.T) {
	report, _ := pushTo(t, routeAccess(), "earlier-0123456789ab")
	for _, want := range []string{"not owned by this session", "work,", "work-<topic>", "branches shared by open PRs in its parent's team (its own team for root) or by ancestors"} {
		if !strings.Contains(report, want) {
			t.Errorf("the refusal does not say %q: %q", want, report)
		}
	}
}

func TestASessionWithNoBranchYetIsToldSo(t *testing.T) {
	access := routeAccess()
	access.recorded = nil
	report, forwarded := pushTo(t, access, "anything")
	if forwarded || !strings.Contains(report, "it has no branch yet, and can push branches shared by open PRs") {
		t.Fatalf("forwarded %v, %q", forwarded, report)
	}
}
