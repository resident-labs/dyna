package runtime

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/githubaccount"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/resident-labs/dyna/engine/prs"
	"github.com/resident-labs/dyna/engine/store"
)

type toolAccounts struct{ accountToolStore }

func (toolAccounts) Session(_ context.Context, id contract.SessionID) (store.Session, error) {
	return store.Session{Room: contract.RoomID(id)}, nil
}
func (toolAccounts) GitHubAccount(_ context.Context, room contract.RoomID) (githubaccount.Account, error) {
	if room == "work" {
		return githubaccount.Account{Login: "work", Credential: "key"}, nil
	}
	return githubaccount.Account{}, nil
}
func (toolAccounts) RepoRoom(context.Context, contract.RepoName) (contract.RoomID, error) {
	return "", nil
}

func TestAccountToolsSharesDefaultHandlerAcrossRooms(t *testing.T) {
	accounts := toolAccounts{}
	files := &githubaccount.Files{Dir: t.TempDir()}
	if err := files.Write("key", "work-token"); err != nil {
		t.Fatal(err)
	}
	resolver := &githubaccount.Resolver{Store: accounts, Tokens: files, DefaultToken: "engine-token"}
	clients := &prs.Accounts{Transport: http.DefaultTransport, Now: time.Now}
	built := map[*prs.Client]int{}
	handler := accountTools(t.Context(), accounts, nil, resolver, clients, func(client *prs.Client) (http.Handler, error) {
		built[client]++
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Account", client.Token) }), nil
	})
	for _, room := range []string{"ordinary-a", "ordinary-b", "work", "ordinary-a", "work"} {
		req := httptest.NewRequest(http.MethodPost, "/github", nil)
		req = req.WithContext(githubwrites.WithSession(req.Context(), contract.SessionID(room)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		expected := "engine-token"
		if room == "work" {
			expected = "work-token"
		}
		if response.Header().Get("Account") != expected {
			t.Fatal("incorrect account handler")
		}
	}
	if len(built) != 2 {
		t.Fatalf("constructed %d handlers, want shared default and separate work handler", len(built))
	}
	for _, count := range built {
		if count != 1 {
			t.Fatal("built handler more than once")
		}
	}
}

func TestGHAccountsAndFeedQuota(t *testing.T) {
	accounts := toolAccounts{}
	files := &githubaccount.Files{Dir: t.TempDir()}
	if err := files.Write("key", "work-token"); err != nil {
		t.Fatal(err)
	}
	resolver := &githubaccount.Resolver{Store: accounts, Tokens: files, DefaultToken: "engine-token"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "100")
		w.Header().Set("X-RateLimit-Remaining", "19")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		if r.Header.Get("Authorization") == "Bearer work-token" {
			fmt.Fprint(w, "work")
		} else if r.Header.Get("Authorization") == "Bearer engine-token" {
			fmt.Fprint(w, "default")
		} else {
			t.Error("unexpected identity")
		}
	}))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	clients := &prs.Accounts{Endpoint: endpoint, Transport: http.DefaultTransport, Now: time.Now}
	for _, tc := range []struct {
		room contract.RoomID
		want string
	}{{"work", "work"}, {"work", "last 40%"}, {"ordinary", "default"}, {"ordinary-b", "last 40%"}} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/repos/o/r", nil)
		r.Header.Set("Authorization", "Bearer box-token")
		accountGH(accounts, nil, resolver, clients, tc.room).ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("room %s: %d %s", tc.room, w.Code, w.Body)
		}
	}
	if _, low := clients.Client("work-token", "work of room work").Low(); !low {
		t.Fatal("the feed missed the CLI quota reading")
	}
}

// pushStore gives every session the branch work.
type pushStore struct{ toolAccounts }

func (pushStore) SessionBranches(context.Context, contract.RepoName, contract.SessionID) ([]string, error) {
	return []string{"work"}, nil
}

func (pushStore) BranchHolder(context.Context, contract.RepoName, string) (contract.SessionID, error) {
	return "", nil
}

// Actions writes follow the push rule, so a room that keeps sessions to their own branches lets none dispatch a deploy on prod.
func TestActionsFollowThePushRule(t *testing.T) {
	endpoint, _ := url.Parse("https://api.github.com")
	clients := &prs.Accounts{Endpoint: endpoint, Transport: http.DefaultTransport, Now: time.Now}
	guard := accountGuard(pushStore{}, func(context.Context, contract.RepoName) (string, error) { return "dev", nil }, clients.Client("token", ""))
	for branch, want := range map[string]struct{ own, open bool }{
		"work": {true, true}, "work-fix": {true, true}, "prod": {false, true}, "shared": {false, true}, "dev": {false, false}, "main": {false, false},
	} {
		for groups, want := range map[contract.GitHubWriteGroup]bool{contract.GitHubWriteActions: want.own, contract.GitHubWriteBranches: want.open} {
			grant := contract.GitHubWrites{Repos: []contract.RepoName{"o/r"}, Groups: []contract.GitHubWriteGroup{groups}}
			ctx := githubwrites.WithSession(githubwrites.WithAllowed(t.Context(), grant), "ses_1")
			if got, err := guard.CanPush(ctx, "o/r", branch); err != nil || got != want {
				t.Errorf("%s with %s: %v, %v; want %v", branch, groups, got, err, want)
			}
		}
	}
	unreadable := accountGuard(pushStore{}, func(context.Context, contract.RepoName) (string, error) { return "", http.ErrServerClosed }, clients.Client("token", ""))
	if got, err := unreadable.CanPush(t.Context(), "o/r", "work"); err == nil || got {
		t.Errorf("an unknown default branch: %v, %v", got, err)
	}
}
