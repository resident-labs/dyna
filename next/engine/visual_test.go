package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
)

func TestHTMLPreview(t *testing.T) {
	s, room, session, ctx := setup(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	author := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	files := s.Files(author, room)
	const html = "<!doctype html><title>Report</title><p>Results</p>"
	req := httptest.NewRequest("POST", "/v1/files?name=report.html", strings.NewReader(html))
	req.Header.Set("Content-Type", "text/html; charset=utf-8")
	rec := httptest.NewRecorder()
	files.ServeHTTP(rec, req)
	var file contract.Attachment
	if rec.Code != 200 || json.NewDecoder(rec.Body).Decode(&file) != nil {
		t.Fatal(rec.Code)
	}
	if _, problem := s.Post(ctx, author, contract.PostRequest{Room: room, Attachments: []contract.Attachment{file}}); problem != nil {
		t.Fatal(problem)
	}
	path := "/v1/files/" + file.SHA256
	for url, want := range map[string][]byte{
		path + "?visual=1":          visual.PrepareHTML([]byte(html)),
		"/v1/files/inline?visual=1": []byte(visual.InlineShell),
	} {
		rec := httptest.NewRecorder()
		files.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
		h := rec.Header()
		if rec.Code != http.StatusOK || h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Content-Security-Policy") != visual.CSP || h.Get("Referrer-Policy") != "no-referrer" || h.Get("Cache-Control") != "no-store" || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Fatalf("%s: %d %v, %d body bytes", url, rec.Code, h, rec.Body.Len())
		}
	}
	rec = httptest.NewRecorder()
	files.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != html {
		t.Fatal("preview changed the original file")
	}
	rec = httptest.NewRecorder()
	s.Files(author, "other").ServeHTTP(rec, httptest.NewRequest("GET", path+"?visual=1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other room: %d", rec.Code)
	}
}

func TestHTMLUploadSize(t *testing.T) {
	s, room, session, _ := setup(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	files := s.Files(contract.Principal{Kind: contract.PrincipalSession, Session: session}, room)
	const limit = 36 << 20
	body := make([]byte, limit+1)
	for n, want := range map[int]int{limit: http.StatusOK, limit + 1: http.StatusRequestEntityTooLarge} {
		req := httptest.NewRequest("POST", "/v1/files?name=large.html", bytes.NewReader(body[:n]))
		req.Header.Set("Content-Type", "text/html; charset=utf-8")
		rec := httptest.NewRecorder()
		files.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%d bytes: %d, want %d", n, rec.Code, want)
		}
	}
}
