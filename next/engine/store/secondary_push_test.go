package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	gitroute "github.com/resident-labs/dyna/engine/git"
	"github.com/resident-labs/dyna/engine/store"
)

type pushTransport func(*http.Request) (*http.Response, error)

func (f pushTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPushToAnotherRoomRepository(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "r", "r", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []contract.RepoName{"o/primary", "o/secondary"} {
		if err := s.AddRoomRepo(ctx, "r", repo, repo == "o/primary"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,room,name,repo,profile,state,goal,created_at) VALUES
			('a','r','work','o/primary','p','open','',0),('b','r','other','o/Secondary','p','open','',0)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at)
			SELECT 'box-'||id,id,'','agent','ready','','',0,0 FROM sessions`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"main", "master", "HEAD", "work"} {
		if err := s.AddBranch(ctx, "o/primary", "a", branch, time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddBranch(ctx, "o/Secondary", "b", "work-taken", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddBranch(ctx, "o/primary", "b", "work-source-held", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		repo      contract.RepoName
		branches  []string
		status    int
		own, open bool // forwarded when the room keeps sessions to their own branches, and when it opens the others
	}{
		{"own branch and topic", "o/secondary", []string{"work", "work-fix"}, http.StatusOK, true, true},
		{"held in destination", "o/secondary", []string{"work-taken"}, http.StatusOK, false, true},
		{"held in source", "o/secondary", []string{"work-source-held"}, http.StatusOK, false, true},
		{"all or nothing", "o/secondary", []string{"work", "work-taken"}, http.StatusOK, false, true},
		{"another name", "o/secondary", []string{"shared"}, http.StatusOK, false, true},
		{"not in room", "o/outside", []string{"work"}, http.StatusForbidden, false, false},
		{"main", "o/secondary", []string{"main"}, http.StatusOK, false, false},
		{"master", "o/secondary", []string{"master"}, http.StatusOK, false, false},
		{"HEAD", "o/secondary", []string{"HEAD"}, http.StatusOK, false, false},
		{"default branch", "o/secondary", []string{"work-default"}, http.StatusOK, false, false},
		{"primary default matching a topic", "o/primary", []string{"work-default"}, http.StatusOK, false, false},
		{"ordinary own-repo push", "o/primary", []string{"work"}, http.StatusOK, true, true},
	} {
		for groups, want := range map[contract.GitHubWriteGroup]bool{contract.GitHubWritePulls: tc.own, contract.GitHubWriteBranches: tc.open} {
			t.Run(tc.name+"/"+string(groups), func(t *testing.T) {
				var body strings.Builder
				for i, branch := range tc.branches {
					line := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/" + branch
					if i == 0 {
						line += "\x00report-status"
					}
					fmt.Fprintf(&body, "%04x%s", len(line)+4, line)
				}
				body.WriteString("0000PACK")
				target := &url.URL{Scheme: "https", Host: "github.com"}
				var forwarded bool
				transport := pushTransport(func(r *http.Request) (*http.Response, error) {
					forwarded = true
					if r.URL.Path != "/"+string(tc.repo)+".git/git-receive-pack" {
						t.Errorf("wrong upstream path %s", r.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
				})
				w := httptest.NewRecorder()
				gitroute.Handler(target, transport, "secret", "a", "r", s, func(context.Context, contract.RoomID) (contract.GitHubWrites, error) {
					return contract.GitHubWrites{Repos: []contract.RepoName{"o/primary", "o/secondary"}, Groups: []contract.GitHubWriteGroup{groups}}, nil
				}, func(_ context.Context, repo contract.RepoName) (string, error) {
					if repo != tc.repo {
						t.Errorf("looked up the default branch of %q while pushing to %q", repo, tc.repo)
					}
					return "work-default", nil
				}).ServeHTTP(w, httptest.NewRequest("POST", "/git/"+string(tc.repo)+".git/git-receive-pack", strings.NewReader(body.String())))
				if w.Code != tc.status || forwarded != want {
					t.Errorf("response %d %q, forwarded %v, want %v", w.Code, w.Body.String(), forwarded, want)
				}
			})
		}
	}
}
