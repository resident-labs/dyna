package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/githubmcp"
	"github.com/resident-labs/dyna/engine/githubwrites"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type githubToolsService struct {
	fakeService
	tools http.Handler
}

func (s *githubToolsService) GitHubTools() http.Handler { return s.tools }

// A box socket passes /github/ to the service's GitHub tools. Without them it says why, and the owner's socket has no such route.
func TestBoxSocketServesGitHubTools(t *testing.T) {
	var reached []string
	service := &githubToolsService{tools: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	})}
	boxCaller := Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "ses_a"}, Box: "box_a", Room: "room_a"}
	get := func(a *API, c Caller) (int, string) {
		t.Helper()
		server := httptest.NewServer(a.handler(c))
		defer server.Close()
		response, err := http.Post(server.URL+"/github/", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(data)
	}
	if status, _ := get(New(service, nil), boxCaller); status != http.StatusAccepted || len(reached) != 1 || reached[0] != "POST /github/" {
		t.Fatalf("box: %d %v", status, reached)
	}
	if status, body := get(New(service, nil), Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}); status != http.StatusNotFound || len(reached) != 1 {
		t.Fatalf("owner: %d %s", status, body)
	}
	service.tools = nil
	if status, body := get(New(service, nil), boxCaller); status != http.StatusServiceUnavailable || !strings.Contains(body, "no GitHub token") {
		t.Fatalf("no tools: %d %s", status, body)
	}
	if status, body := get(New(&fakeService{}, nil), boxCaller); status != http.StatusServiceUnavailable || !strings.Contains(body, "no GitHub token") {
		t.Fatalf("a service without tools: %d %s", status, body)
	}
}

type githubWritesService struct {
	githubToolsService
	byRoom map[contract.RoomID]contract.GitHubWrites
}

func (s *githubWritesService) GitHubWritesOf(_ context.Context, room contract.RoomID) (contract.GitHubWrites, error) {
	return s.byRoom[room], nil
}

// The writes a box's request may make are those of the room its socket was opened for. A room named in the request's headers,
// query or body changes nothing, a room with none gets none, and the read path gets none.
func TestGitHubToolsGetTheSocketsRoomWrites(t *testing.T) {
	var seen []contract.GitHubWrites
	service := &githubWritesService{byRoom: map[contract.RoomID]contract.GitHubWrites{
		"room_a": {Repos: []contract.RepoName{"acme/app"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues}},
	}}
	service.tools = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, githubwrites.AllowedFrom(r.Context()))
		if caller := githubwrites.SessionFrom(r.Context()); caller != "ses" {
			t.Errorf("socket caller = %q", caller)
		}
	})
	call := func(room contract.RoomID, path string) {
		server := httptest.NewServer(New(service, nil).handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "ses"}, Box: "box", Room: room}))
		defer server.Close()
		request, _ := http.NewRequest("POST", server.URL+path+"?room=room_a", strings.NewReader(`{"room":"room_a","session":"other"}`))
		request.Header.Set("X-Dyna-Room", "room_a")
		request.Header.Set("X-Dyna-Session", "other")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
	call("room_a", "/github/")
	call("room_b", "/github/")
	// A workflow agent's path reads only, whatever its room allows.
	call("room_a", contract.GitHubReadPath)
	if len(seen) != 3 || !seen[0].On() || !seen[0].Allows("acme/app") || seen[1].On() || seen[2].On() {
		t.Fatalf("grants seen: %+v", seen)
	}
}

// A box socket serves GitHub's tools at /github/ in full and at /github-agy/ as agy declares them: github_help is in the second
// listing and not in the first, from the service's one handler.
func TestBoxSocketServesTheAgyGitHubListing(t *testing.T) {
	handler, err := githubmcp.Handler(t.Context(), "token", transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("a listing reached GitHub") }), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(New(&githubToolsService{tools: handler}, nil).handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "ses_a"}, Box: "box_a", Room: "room_a"}))
	defer server.Close()
	names := func(path string) []string {
		t.Helper()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "agy", Version: "test"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL + path}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		listed, err := session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	full, agy := names("/github/"), names(contract.GitHubAgyPath)
	if slices.Contains(full, "github_help") || !slices.Contains(agy, "github_help") || !slices.Contains(full, "search_code") || len(agy) != len(full)+1 {
		t.Fatalf("full %v\nagy %v", full, agy)
	}
}

// A box socket serves the agy exit only to a box whose agent the engine stored as serving agy, and only until the Antigravity
// cutover begins; a service that cannot say refuses too. An allowed box still gets a refusal of a host that is not Google's
// before anything is dialled.
func TestBoxSocketServesTheAgyExitOnlyToAnAgyBox(t *testing.T) {
	for name, c := range map[string]struct {
		service Service
		reason  string
	}{
		"not an agy box":      {&fakeService{}, "does not serve agy"},
		"compute only":        {&harnessService{}, "does not serve agy"},
		"service cannot say":  {&harnessService{harness: contract.HarnessAgy, err: errors.New("unavailable")}, "does not serve agy"},
		"agy box, cutover":    {&harnessService{harness: contract.HarnessAgy, cutover: true}, "moved out of boxes"},
		"agy box, other host": {&harnessService{harness: contract.HarnessAgy}, "does not serve example.com"},
	} {
		server := httptest.NewServer(New(c.service, nil).handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "ses_a"}, Box: "box_a", Room: "room_a"}))
		response, err := http.Post(server.URL+contract.AgyExitPath+"example.com:443", "", nil)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusForbidden || !strings.Contains(response.Header.Get("X-Dyna-Exit"), c.reason) {
			t.Errorf("%s: %d %q", name, response.StatusCode, response.Header.Get("X-Dyna-Exit"))
		}
	}
}

func TestAgyAgentGetsCompactReadOnlyGitHubTools(t *testing.T) {
	c := testConversation
	c.Agent = "wf-a"
	c.Activation.Provider = contract.ProviderAgy
	service := &githubWritesService{byRoom: map[contract.RoomID]contract.GitHubWrites{
		c.Room: {Repos: []contract.RepoName{"acme/app"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues}},
	}}
	var path string
	service.tools = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if githubwrites.AllowedFrom(r.Context()).On() {
			t.Error("agent inherited the session's GitHub writes")
		}
	})
	a := New(service, nil)
	a.SetConversations(&conversationEngine{turn: "turn-1"})
	h := a.Conversation(c, nil, keep(t))
	if w := send(h, "POST", contract.GitHubReadPath, nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); w.Code != http.StatusOK || path != contract.GitHubAgyPath {
		t.Fatalf("got %d, path %q", w.Code, path)
	}
}
