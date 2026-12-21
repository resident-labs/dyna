package api

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
)

func TestVisualShare(t *testing.T) {
	const html = "<b>hello</b>"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(html)))
	path := "/v1/visual-share/" + digest
	api := New(&fakeService{}, nil)
	admin := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeAdmin}}
	limited := admin
	limited.Scopes = []contract.Scope{contract.ScopeRead, contract.ScopeOperate, contract.ScopeFiles}
	link := "/" + strings.Repeat("d", 64) + "/" + strings.Repeat("a", 36)
	call := func(c Caller, method, query, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path+query, strings.NewReader(body))
		req.Header.Set("Cookie", "dyna_device=private")
		if method == "DELETE" {
			req.Header.Set("X-Visual-Link", link)
		}
		rec := httptest.NewRecorder()
		api.handler(c).ServeHTTP(rec, req)
		return rec
	}
	for _, c := range []Caller{boxCaller(), limited} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			if got := call(c, method, "?hours=1", html); got.Code != 403 {
				t.Fatalf("%s: %d", method, got.Code)
			}
		}
	}
	secret := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(secret, []byte("example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DYNA_SHARE_TOKEN_FILE", secret)
	t.Setenv("DYNA_SHARE_URL", "http://insecure.example")
	if got := call(admin, "GET", "", ""); got.Code != 503 {
		t.Fatal(got.Code)
	}
	worker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manage/"+digest || r.Header.Get("Authorization") != "Bearer example" || r.Header.Get("Cookie") != "" {
			t.Error("incorrect worker request")
		}
		switch r.Method {
		case "PUT":
			doc, _ := io.ReadAll(r.Body)
			if !bytes.Equal(doc, visual.PrepareHTML([]byte(html))) || r.URL.RawQuery != "hours=168" {
				t.Error("unexpected visual upload")
			}
			fmt.Fprintf(w, `{"path":%q,"expires":123,"url":"https://untrusted.example/","secret":"example"}`, link)
		case "DELETE":
			if r.Header.Get("X-Visual-Link") != link {
				t.Error("missing precondition")
			}
			io.WriteString(w, "{}")
		case "GET":
			http.Redirect(w, r, "/somewhere", http.StatusFound)
		}
	}))
	defer worker.Close()
	t.Setenv("DYNA_SHARE_URL", worker.URL)
	orig := shareClient.Transport
	shareClient.Transport = worker.Client().Transport
	defer func() { shareClient.Transport = orig }()
	for _, tc := range []struct {
		method, query, body string
		want                int
	}{
		{"PUT", "?hours=2", html, 400},
		{"PUT", "?hours=1", "wrong", 400},
		{"GET", "", "", 502},
		{"PUT", "?hours=168", html, 200},
		{"DELETE", "", "", 200},
	} {
		got := call(admin, tc.method, tc.query, tc.body)
		if got.Code != tc.want || strings.Contains(got.Body.String(), "example") {
			t.Fatalf("%s: %d %s", tc.method, got.Code, got.Body.String())
		}
		if tc.method == "PUT" && tc.want == 200 && !strings.Contains(got.Body.String(), worker.URL+link) {
			t.Fatal(got.Body.String())
		}
	}
}
