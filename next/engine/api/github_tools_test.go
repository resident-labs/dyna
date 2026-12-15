package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

// The private GitHub read handler is available only through the box socket.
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
		response, err := http.Post(server.URL+contract.GitHubReadPath, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(data)
	}
	if status, _ := get(New(service, nil), boxCaller); status != http.StatusAccepted || len(reached) != 1 || reached[0] != "POST "+contract.GitHubReadPath {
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

// Neither old model path is served and the remaining handler is always read-only.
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
	if len(seen) != 1 || seen[0].On() {
		t.Fatalf("grants seen: %+v", seen)
	}
}

func TestBoxSocketAlwaysRefusesLegacyAgyExit(t *testing.T) {
	for _, harness := range []contract.Harness{"", contract.HarnessPig, contract.HarnessAgy} {
		svc := &harnessService{harness: harness}
		w := request(New(svc, nil).handler(boxCaller()), contract.AgyExitPath+"example.com:443", "")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get("X-Dyna-Exit"), "retired") || svc.lookedUp != "" {
			t.Fatal(harness, w.Code, w.Header())
		}
	}
}

func TestAgentGetsPinnedReadOnlyGitHubTools(t *testing.T) {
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
	for _, turn := range []string{"", "previous"} {
		if w := send(h, "POST", contract.GitHubReadPath, map[string]string{contract.TurnHeader: turn}, `{}`); w.Code == http.StatusOK || path != "" {
			t.Fatalf("accepted %q: %d", turn, w.Code)
		}
	}
	if w := send(h, "POST", contract.GitHubReadPath, map[string]string{contract.TurnHeader: "turn-1"}, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); w.Code != http.StatusOK || path != contract.GitHubReadPath {
		t.Fatalf("got %d, path %q", w.Code, path)
	}
}

func TestStockGHSocketScope(t *testing.T) {
	s := &githubWritesService{byRoom: map[contract.RoomID]contract.GitHubWrites{"a": {Repos: []contract.RepoName{"o/r"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues}}}}
	a := New(s, nil)
	runtime := &conversationEngine{}
	a.SetConversations(runtime)
	a.SetGHRoute(func(room contract.RoomID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if room != "a" || githubwrites.SessionFrom(r.Context()) != "s" || r.URL.Path != "/graphql" {
				t.Errorf("wrong caller or path: %s %s %s", room, githubwrites.SessionFrom(r.Context()), r.URL.Path)
			}
			if githubwrites.AllowedFrom(r.Context()).Allows("o/r") {
				w.WriteHeader(http.StatusAccepted)
			} else {
				w.WriteHeader(http.StatusForbidden)
			}
		})
	})
	box := a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Box: "b", Room: "a"})
	owner := a.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}})
	for _, tc := range []struct {
		h    http.Handler
		path string
		code int
	}{{box, "/gh/", 202}, {box, "/gh-read/", 403}, {owner, "/gh/", 404}, {owner, "/gh-read/", 404}} {
		w := send(tc.h, "POST", tc.path+"graphql", map[string]string{"X-Dyna-Session": "other", "X-Dyna-Room": "b"}, "{}")
		if w.Code != tc.code {
			t.Fatalf("%s got %d, want %d: %s", tc.path, w.Code, tc.code, w.Body)
		}
	}
	delete(s.byRoom, "a")
	if w := send(box, "POST", "/gh/graphql", nil, "{}"); w.Code != 403 {
		t.Fatal("stale room grant")
	}
	runtime.endedTask = true
	for _, prefix := range []string{"/gh/", "/gh-read/"} {
		if w := send(box, "POST", prefix+"graphql", nil, "{}"); w.Code != http.StatusConflict {
			t.Fatalf("ended task: %d %s", w.Code, w.Body)
		}
	}
}

// A workflow in a room with writes still reaches only the read-only backend.
func TestAgentGitHubReadExecutesOnlyReads(t *testing.T) {
	c := testConversation
	c.Agent = "reader"
	backend, err := githubmcp.Handler(t.Context(), "fixture", transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/branches" {
			t.Errorf("unexpected upstream call: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`[{"name":"fixture-branch","commit":{"sha":"abc"}}]`))}, nil
	}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := &githubWritesService{githubToolsService: githubToolsService{tools: backend}, byRoom: map[contract.RoomID]contract.GitHubWrites{c.Room: {Repos: []contract.RepoName{"o/r"}, Groups: []contract.GitHubWriteGroup{contract.GitHubWriteIssues}}}}
	a := New(svc, nil)
	a.SetConversations(&conversationEngine{turn: "attempt"})
	h := a.Conversation(c, nil, keep(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(contract.TurnHeader, "attempt")
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "dyna"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL + contract.GitHubReadPath, DisableStandaloneSSE: true}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	read, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_branches", Arguments: map[string]string{"owner": "o", "repo": "r"}})
	if err != nil || read.IsError || len(read.Content) == 0 || !strings.Contains(read.Content[0].(*mcp.TextContent).Text, "fixture-branch") {
		t.Fatalf("read: %v %+v", err, read)
	}
	write, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "issue_write", Arguments: map[string]string{"method": "create", "owner": "o", "repo": "r", "title": "fixture"}})
	if err == nil && !write.IsError {
		t.Fatalf("write: %+v", write)
	}
}
