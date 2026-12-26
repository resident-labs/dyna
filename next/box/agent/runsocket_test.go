package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/resident-labs/dyna/harness/testutil"
)

// The shell can upload a file and post to the parent, but cannot pick a sender or a recipient.
func TestAgentSocketAllowsOnlyPostAndReads(t *testing.T) {
	var read, change contract.Method
	for _, row := range tools.Methods() {
		switch {
		case row.Access == tools.UserAccess && row.Scope == contract.ScopeRead && read == "":
			read = row.Method
		case row.Access == tools.UserAccess && row.Scope != contract.ScopeRead && row.Method != contract.MethodPost && change == "":
			change = row.Method
		}
	}
	ctx := t.Context()
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files":
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "notes" || r.URL.Query().Get("name") != "notes.md" {
				t.Errorf("upload %s: %s, %v", r.URL, data, err)
			}
			fmt.Fprint(w, `{"name":"notes.md"}`)
			return
		case "/v1/" + string(read):
		case "/v1/" + string(contract.MethodAgentPost):
			var req contract.AgentPostRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID != "first" || req.Text != "halfway" || req.Data != `{"n":1}` || len(req.Attachments) != 1 || req.Attachments[0].Name != "notes.md" {
				t.Errorf("post %+v, %v", req, err)
			}
		default:
			t.Errorf("unexpected call %s", r.URL)
		}
		fmt.Fprint(w, `{}`)
	})
	go client.Run(ctx)
	socket, err := client.agentSocket(ctx, t.TempDir(), "first")
	if err != nil {
		t.Fatal(err)
	}
	cli := NewClient(socket)
	file := filepath.Join(t.TempDir(), "notes.md")
	writeFile(t, file, "notes")
	attachment, err := post.UploadHTTP(ctx, cli.http, "", file)
	if err != nil || attachment.Name != "notes.md" {
		t.Fatalf("upload %+v, %v", attachment, err)
	}
	if _, err := cli.post(ctx, contract.MethodPost, []byte(`{"id":"other","text":"halfway","data":"{\"n\":1}","attachments":[{"name":"notes.md"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.post(ctx, read, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, method := range []contract.Method{contract.MethodPost, change, contract.MethodAgentPost, contract.MethodWorkflow2Post} {
		_, err := cli.post(ctx, method, []byte(`{"text":"hi","mentions":["root"]}`))
		var refused apiError
		if !errors.As(err, &refused) || refused.code != contract.ErrForbidden {
			t.Fatalf("%s: %v", method, err)
		}
	}
}

// Ending one turn unlinks just its socket. A shell left behind cannot post as a later turn.
func TestAgentSocketsFollowTheirTurns(t *testing.T) {
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req contract.AgentPostRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/"+string(contract.MethodAgentPost) || string(req.ID) != req.Text {
			t.Errorf("%s: %+v, %v", r.URL.Path, req, err)
		}
		fmt.Fprint(w, `{}`)
	})
	go client.Run(t.Context())
	dir := t.TempDir()
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, err := client.agentSocket(first, dir, "one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := client.agentSocket(t.Context(), dir, "two")
	if err != nil || a == b {
		t.Fatalf("sockets %s and %s, %v", a, b, err)
	}
	send := func(path, text string) error {
		_, err := NewClient(path).post(t.Context(), contract.MethodPost, []byte(`{"text":"`+text+`"}`))
		return err
	}
	if err := send(a, "one"); err != nil {
		t.Fatal(err)
	}
	cancel()
	testutil.Eventually(t, 5*time.Second, "first socket gone", func() bool {
		_, err := os.Stat(a)
		return os.IsNotExist(err)
	})
	if err := send(a, "one"); err == nil {
		t.Fatal("a closed turn could still post")
	}
	if err := send(b, "two"); err != nil {
		t.Fatal(err)
	}
}

// A workflow agent's command that runs in compute for a harness elsewhere has the agent's own socket and the build lock's
// shims, as one in the box does: its CLI post reaches the agent's parent as that agent, and the socket closes with the call.
func TestAnAgentsCommandInComputePostsAsTheAgent(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	posts := make(chan contract.AgentPostRequest, 1)
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req contract.AgentPostRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/"+string(contract.MethodAgentPost) {
			t.Errorf("%s: %+v, %v", r.URL, req, err)
		}
		posts <- req
		fmt.Fprint(w, `{}`)
	})
	go client.Run(t.Context())
	sockets, shims := t.TempDir(), filepath.Join(t.TempDir(), "build-lock")
	jobs := shell.New(shell.Config{After: time.After})
	t.Cleanup(jobs.Close)
	tools := compute.New(jobs)
	tools.AgentShell = func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentShell(ctx, id, sockets, shims)
	}
	args, _ := json.Marshal(map[string]string{"command": `curl -sf --unix-socket "$DYNA_SOCKET" -d '{"text":"from the shell"}' http://dyna/v1/post && echo; echo shims=${PATH%%:*}`})
	scope := contract.ToolScope{Dir: t.TempDir(), Worker: true, Tools: contract.AgentTools, Agent: "agent_1"}
	result := tools.Call(t.Context(), scope, contract.ToolRequest{Turn: "agent_1", Call: "toolu_1", Root: "toolu_1", Tool: "bash", Args: args})
	var out strings.Builder
	for _, block := range result.Content {
		out.WriteString(block.Text)
	}
	if result.Error != "" || result.IsError || !strings.Contains(out.String(), "shims="+shims) {
		t.Fatalf("%+v", result)
	}
	if req := <-posts; req.ID != "agent_1" || req.Text != "from the shell" {
		t.Fatalf("posted %+v", req)
	}
	testutil.Eventually(t, 5*time.Second, "socket gone after the call", func() bool {
		entries, err := os.ReadDir(sockets)
		return err == nil && len(entries) == 0
	})
}

func TestAgentShellOverridesSessionGH(t *testing.T) {
	c := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("local credentials were forwarded")
		}
		fmt.Fprint(w, r.URL.RequestURI())
	})
	root := t.TempDir()
	parent, err := c.GHSocket(t.Context(), root, contract.GHPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_CONFIG_DIR", parent)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prefix, err := c.agentShell(ctx, "worker", root, root)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", prefix+`; test "$DYNA_CLI_SCOPE" = agent && test -S "$DYNA_SOCKET" && printf %s "$GH_CONFIG_DIR"`).Output()
	if err != nil || string(out) == parent {
		t.Fatalf("worker GH_CONFIG_DIR %q: %v", out, err)
	}
	for dir, want := range map[string]string{parent: "/gh/", string(out): "/gh-read/"} {
		host, err := os.ReadFile(filepath.Join(dir, "hosts.yml"))
		if err != nil || !strings.Contains(string(host), "dyna-placeholder") {
			t.Fatalf("gh hosts config: %v", err)
		}
		config, err := os.ReadFile(filepath.Join(dir, "config.yml"))
		socket := filepath.Join(dir, "s")
		if err != nil || !strings.Contains(string(config), socket) {
			t.Fatalf("gh socket config %q: %v", config, err)
		}
		gh := NewClient(socket)
		for _, path := range []string{"/repos/o/r?ref=abc", "/graphql", "/../gh/graphql", "/%2e%2e/gh/graphql"} {
			req, _ := http.NewRequest("POST", "http://api.github.com"+path, nil)
			req.Header.Set("Authorization", "Bearer dummy")
			req.Header.Set("Cookie", "dummy")
			res, err := gh.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if strings.Contains(path, "/gh/") {
				if res.StatusCode != 403 {
					t.Errorf("path %s escaped its prefix: %d", path, res.StatusCode)
				}
			} else if string(body) != want+path[1:] {
				t.Errorf("path %q went to %q", path, body)
			}
		}
	}
	cancel()
	testutil.Eventually(t, 5*time.Second, "worker gh config removed", func() bool { _, err := os.Stat(string(out)); return os.IsNotExist(err) })
	if _, err := os.Stat(filepath.Join(parent, "s")); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowListOmitsRootOnlyServers(t *testing.T) {
	ctx := t.Context()
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(contract.AddonListResponse{Items: []contract.Addon{
			{Kind: contract.AddonMCP, Name: "visible"}, {Kind: contract.AddonMCP, Name: "private", RootOnly: true},
		}})
	})
	go client.Run(ctx)
	socket, err := client.agentSocket(ctx, t.TempDir(), "agent")
	if err != nil {
		t.Fatal(err)
	}
	cli := NewClient(socket)
	data, err := cli.post(ctx, contract.MethodMCPList, []byte(`{}`))
	if err != nil || !strings.Contains(string(data), "visible") || strings.Contains(string(data), "private") {
		t.Fatalf("MCP list: %s %v", data, err)
	}
}
