package githubwrites

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/resident-labs/dyna/contract"
)

type cliRequest struct {
	mutations   []string
	issueFields bool
}

// GitHub sends a short-lived SAS or signed Actions URL for log and artifact downloads.
// Accept one hop from the canonical API only. Never return the URL, blob
// headers or storage errors (which can echo the signature) to the caller.
var actionDownloadHost = regexp.MustCompile(`^([a-z0-9]{3,24}\.blob\.core\.windows\.net|(pipelines|results-receiver)\.actions\.githubusercontent\.com)$`)

func (g *Guard) downloadAction(w http.ResponseWriter, r *http.Request, location string) bool {
	get, err := http.NewRequestWithContext(r.Context(), http.MethodGet, location, nil)
	if err != nil || get.URL.Scheme != "https" || get.URL.User != nil || get.URL.Fragment != "" || !actionDownloadHost.MatchString(get.URL.Host) {
		return false
	}
	query := get.URL.Query()
	if query.Get("sig") == "" && query.Get("signature") == "" && query.Get("token") == "" {
		return false
	}
	response, err := g.Base.RoundTrip(get)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	kind := "application/zip"
	if strings.Contains(r.URL.Path, "/actions/jobs/") {
		kind = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", kind)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, response.Body)
	return true
}

// ServeCLI builds a fresh request to the engine's GitHub endpoint. The box controls
// neither the authority nor authentication. RoundTrip never follows a redirect.
func (g Guard) ServeCLI(w http.ResponseWriter, r *http.Request, token string, room contract.RoomID) {
	status := http.StatusForbidden
	var reason contract.GitHubWriteReason
	g.cli = &cliRequest{}
	defer func() {
		if status >= 400 || len(g.cli.mutations) > 0 || (r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != "/graphql") {
			slog.InfoContext(r.Context(), "GitHub CLI", "room", room, "session", SessionFrom(r.Context()), "method", r.Method, "path", r.URL.Path, "mutations", g.cli.mutations, "status", status, "reason", reason)
		}
	}()
	fail := func(code int, message string) {
		status = code
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": message, "reason": reason})
	}
	if token == "" {
		fail(http.StatusServiceUnavailable, "the room has no GitHub credential")
		return
	}
	u := r.URL
	if u.RawPath != "" || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path || strings.ContainsAny(u.Path, "%\\\x00\r\n") {
		reason = contract.GitHubWriteRouteNotAllowed
		fail(http.StatusForbidden, "expected a canonical GitHub API path")
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if read && !allowedRead(u) {
		reason = contract.GitHubWriteRouteNotAllowed
		fail(http.StatusForbidden, "this GitHub read is not available through gh")
		return
	}
	target := *g.API
	target.Path = strings.TrimRight(target.Path, "/") + u.Path
	// The branch is one API parameter even when its name contains slashes.
	if read {
		if match := branchRules.FindStringSubmatch(u.Path); match != nil {
			target.RawPath = strings.TrimRight(g.API.EscapedPath(), "/") + match[1] + url.PathEscape(match[2])
		}
	}
	target.RawQuery, target.ForceQuery = u.RawQuery, u.ForceQuery
	out := (&http.Request{Method: r.Method, URL: &target, Header: make(http.Header)}).WithContext(r.Context())
	if !read {
		out.Body, out.ContentLength = r.Body, r.ContentLength
	}
	for _, key := range []string{"Accept", "Content-Type", "If-None-Match", "If-Modified-Since", "X-GitHub-Api-Version"} {
		if v := r.Header.Get(key); v != "" {
			out.Header.Set(key, v)
		}
	}
	out.Header.Set("User-Agent", "dyna gh")
	out.Header.Set("Authorization", "Bearer "+token)
	response, err := g.RoundTrip(out)
	if err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			reason = refused.Reason
			fail(http.StatusForbidden, strings.ReplaceAll(refused.Error(), token, "***"))
			return
		}
		fail(http.StatusBadGateway, strings.ReplaceAll(err.Error(), token, "***"))
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusFound && r.Method == http.MethodGet && actionDownloads.MatchString(u.Path) {
		if !g.downloadAction(w, r, response.Header.Get("Location")) {
			fail(http.StatusBadGateway, "GitHub Actions download unavailable")
			return
		}
		status = http.StatusOK
		return
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 && response.StatusCode != http.StatusNotModified {
		fail(http.StatusBadGateway, "GitHub returned a redirect. Use the canonical API path.")
		return
	}
	for _, key := range []string{"Content-Type", "ETag", "Last-Modified", "Link", "Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "X-RateLimit-Resource"} {
		if v := response.Header.Get(key); v != "" && !strings.Contains(v, token) {
			w.Header().Set(key, v)
		}
	}
	status = response.StatusCode
	// Authenticated profiles also carry billing, private email and account settings.
	if status == http.StatusOK && r.Method == http.MethodGet && profile.MatchString(u.Path) {
		var fields map[string]json.RawMessage
		if json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&fields) != nil {
			fail(http.StatusBadGateway, "invalid GitHub profile")
			return
		}
		for k := range fields {
			switch k {
			case "login", "name", "id", "node_id", "type", "url", "html_url", "avatar_url", "bio", "description", "company", "blog", "location", "created_at", "updated_at", "public_repos", "public_gists", "followers", "following":
			default:
				delete(fields, k)
			}
		}
		_ = json.NewEncoder(w).Encode(fields)
		return
	}
	w.WriteHeader(status)
	if status != http.StatusNotModified && r.Method != http.MethodHead {
		_, _ = io.Copy(w, response.Body)
	}
}
