package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box/visual"
)

var shareClient = &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var sharePath = regexp.MustCompile(`^/[a-f0-9]{64}/[a-f0-9-]{36}$`)
var sourceHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

type visualLink struct {
	Path    string `json:"path,omitempty"`
	Expires int64  `json:"expires,omitempty"`
	URL     string `json:"url,omitempty"`
}

func visualShare(w http.ResponseWriter, r *http.Request) {
	origin, err := url.Parse(os.Getenv("DYNA_SHARE_URL"))
	secret, readErr := os.ReadFile(os.Getenv("DYNA_SHARE_TOKEN_FILE"))
	token := strings.TrimSpace(string(secret))
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || readErr != nil || token == "" {
		http.Error(w, "Sharing is not configured on this engine.", 503)
		return
	}
	base := "https://" + origin.Host
	hash := r.PathValue("digest")
	if !sourceHash.MatchString(hash) {
		writeError(w, invalid())
		return
	}
	target := base + "/manage/" + hash
	var body io.Reader
	switch r.Method {
	case http.MethodPut:
		hours := r.URL.Query().Get("hours")
		if hours != "1" && hours != "24" && hours != "168" {
			writeError(w, invalid())
			return
		}
		doc, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 25<<20))
		if err != nil {
			http.Error(w, "Visuals can be up to 25 MiB.", 413)
			return
		}
		if fmt.Sprintf("%x", sha256.Sum256(doc)) != hash {
			writeError(w, invalid())
			return
		}
		target += "?hours=" + hours
		body = bytes.NewReader(visual.PrepareHTML(doc))
	case http.MethodDelete:
		if !sharePath.MatchString(r.Header.Get("X-Visual-Link")) {
			writeError(w, invalid())
			return
		}
	case http.MethodGet:
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if r.Method == http.MethodDelete {
		req.Header.Set("X-Visual-Link", r.Header.Get("X-Visual-Link"))
	}
	res, err := shareClient.Do(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer res.Body.Close()
	var link visualLink
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&link) != nil || link.Path != "" && !sharePath.MatchString(link.Path) {
		w.WriteHeader(502)
		return
	}
	link.URL = ""
	if link.Path != "" {
		link.URL = base + link.Path
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(link)
}
