package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
	"github.com/resident-labs/dyna/harness/testutil"
)

// pigAgents runs agents on real PiG sessions against the scripted model, working in work, with post going to posted.
func pigAgents(t *testing.T, model *pigtest.Model, work string, post agentPost) (*Agents, *agentRecorder) {
	t.Helper()
	agentDir := pigtest.AgentDir(t, model, `{}`)
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	sessions := filepath.Join(agentDir, "sessions")
	engine := newAgentRecorder()
	return NewAgents(context.Background(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions, Slots: 4,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, toolCall func()) (agentSession, error) {
			return openAgent(ctx, agentBox{AgentDir: agentDir, Workdir: work, Core: "core", Post: post}, models, turn, dir, toolCall)
		},
	}), engine
}

func workflowTurn(id contract.AgentID, prompt string) contract.AgentTurn {
	return contract.AgentTurn{ID: id, Name: "wf_1/" + string(id), Tools: contract.AgentTools, Instructions: "You work for a workflow.", Prompt: prompt, Run: "wf_1", Node: string(id),
		Profile: contract.WorkflowProfile{Name: "test", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}
}

// A workflow agent works in a worktree the box made for it: it writes and runs commands there, and what it leaves uncommitted
// is committed after it, on the worktree's branch, while the main tree stays as it was.
func TestAWorkflowAgentWritesInItsWorktreeAndItsLeftoversAreCommitted(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@dyna.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@dyna.invalid")
	repo := filepath.Join(t.TempDir(), "repo")
	gitIn(t, filepath.Dir(repo), "init", "-b", "main", repo)
	writeFile(t, filepath.Join(repo, "shared.txt"), "first\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-m", "start")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	tree := filepath.Join(t.TempDir(), "runs", "wf_1", "n1")
	if err := addWorktree(context.Background(), repo, tree, "main-wf-1", base); err != nil {
		t.Fatal(err)
	}
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "write", Input: `{"path":"new.txt","content":"written by the agent\n"}`}},
		[]pigtest.Block{{Tool: "bash", Input: `{"command":"echo more >> shared.txt && pwd"}`}},
		[]pigtest.Block{{Text: "done"}},
	)
	agents, engine := pigAgents(t, model, repo, nil)
	turn := workflowTurn("n1", "add a file")
	turn.Dir = tree
	agents.Turn(turn)
	ended := engine.wait(t)
	if ended.Outcome != contract.TurnCompleted || ended.Final != "done" || ended.ToolCalls != 2 {
		t.Fatalf("ended %+v", ended)
	}
	if want := slices.Clone(contract.AgentTools); !slices.Equal(requestTools(t, model.Requests()[0]), sorted(want)) {
		t.Fatalf("offered %v", requestTools(t, model.Requests()[0]))
	}
	commit, files, err := commitLeftovers(context.Background(), tree, base, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if commit == base || !slices.Equal(files, []string{"new.txt", "shared.txt"}) || gitIn(t, tree, "rev-parse", "--abbrev-ref", "HEAD") != "main-wf-1" {
		t.Fatalf("commit %s files %v", commit, files)
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); err == nil || gitIn(t, repo, "status", "--porcelain") != "" {
		t.Fatal("the agent changed the main tree")
	}
	if again, none, err := commitLeftovers(context.Background(), tree, commit, "n1"); err != nil || again != commit || none == nil || len(none) != 0 {
		t.Fatalf("a clean tree: %s %v %v", again, none, err)
	}
	dropWorktree(context.Background(), repo, tree)
	if _, err := os.Stat(tree); err == nil || gitIn(t, repo, "rev-parse", "main-wf-1") != commit {
		t.Fatal("the tree stayed, or its branch went")
	}
}

func sorted(names []string) []string {
	slices.Sort(names)
	return names
}

// A schema agent's StructuredOutput call is its result. One that answers in a closing message instead has the result read from it;
// one whose answer does not validate is told why, and fails after three turns with its last text.
func TestAWorkflowAgentWithASchemaReturnsAValidatedResult(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"count":{"type":"integer"}},"required":["count"]}`)
	for _, tc := range []struct {
		name    string
		script  [][]pigtest.Block
		result  string
		failure string
	}{
		{"tool", [][]pigtest.Block{{{Tool: "StructuredOutput", Input: `{"result":{"count":3}}`}}}, `{"count":3}`, ""},
		{"closing text", [][]pigtest.Block{{{Text: "Here it is:\n```json\n{\"count\": 4}\n```"}}}, `{"count":4}`, ""},
		{"never valid", [][]pigtest.Block{{{Text: `{"count":"many"}`}}, {{Text: "still many"}}, {{Text: `{"total":1}`}}}, "", "no valid structured result after 3 turns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := pigtest.NewModel(tc.script...)
			agents, engine := pigAgents(t, model, t.TempDir(), nil)
			turn := workflowTurn("s", "count")
			turn.Schema = schema
			agents.Turn(turn)
			ended := engine.wait(t)
			if string(ended.Result) != tc.result || !strings.Contains(ended.Error, tc.failure) {
				t.Fatalf("ended %+v", ended)
			}
			requests := model.Requests()
			if tools := requestTools(t, requests[0]); !slices.Contains(tools, "StructuredOutput") || !strings.Contains(string(requests[0].System), `Result schema:\n{\"type\":\"object\"`) {
				t.Fatalf("tools %v, system %s", tools, requests[0].System)
			}
			if tc.failure != "" && (len(requests) != 3 || ended.Outcome != contract.TurnFailed || ended.RawText != `{"total":1}`) {
				t.Fatalf("%d requests, ended %+v", len(requests), ended)
			}
		})
	}
}

// An agent with Post has a post tool that sends its text and files, its paths placed in its working folder, and names no recipient.
func TestAWorkflowAgentPostsToItsParent(t *testing.T) {
	work := t.TempDir()
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "post", Input: `{"text":"halfway there","paths":["notes.md"]}`}},
		[]pigtest.Block{{Text: "finished"}},
	)
	type sent struct {
		id    contract.AgentID
		text  string
		paths []string
	}
	var mu sync.Mutex
	var posts []sent
	agents, engine := pigAgents(t, model, work, func(_ context.Context, id contract.AgentID, text string, paths []string) error {
		mu.Lock()
		defer mu.Unlock()
		posts = append(posts, sent{id, text, paths})
		return nil
	})
	turn := workflowTurn("p", "work and tell me")
	turn.Post = true
	agents.Turn(turn)
	if ended := engine.wait(t); ended.Final != "finished" {
		t.Fatalf("ended %+v", ended)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 1 || posts[0].id != "p" || posts[0].text != "halfway there" || !slices.Equal(posts[0].paths, []string{"notes.md"}) {
		t.Fatalf("posts %+v", posts)
	}
	var tool struct {
		Name        string
		InputSchema struct {
			Properties map[string]any `json:"properties"`
		} `json:"input_schema"`
	}
	for _, raw := range model.Requests()[0].Tools {
		if json.Unmarshal(raw, &tool) == nil && tool.Name == "post" {
			break
		}
	}
	if tool.Name != "post" || tool.InputSchema.Properties["mentions"] != nil || tool.InputSchema.Properties["to"] != nil {
		t.Fatalf("post tool %+v", tool)
	}
}

// A fast parent can answer before the post returns. PiG should see the steer exactly once on the very next request.
func TestWorkerWaitsForSteerDuringPost(t *testing.T) {
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "post", Input: `{"text":"Which client?","waitForSteer":true}`}},
		[]pigtest.Block{{Text: "finished"}},
	)
	var agents *Agents
	var engine *agentRecorder
	agents, engine = pigAgents(t, model, t.TempDir(), func(ctx context.Context, id contract.AgentID, text string, _ []string) error {
		if !strings.Contains(text, "Waiting up to two minutes") || !strings.Contains(text, "Which client?") {
			t.Errorf("parent got %q", text)
		}
		if !agents.Steer(ctx, id, "Use the v2 client") {
			t.Error("worker already gone")
		}
		return nil
	})
	turn := workflowTurn("answer", "ask your parent")
	turn.Post = true
	agents.Turn(turn)
	if ended := engine.wait(t); ended.Final != "finished" {
		t.Fatalf("ended %+v", ended)
	}
	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("got %d requests", len(requests))
	}
	messages, err := json.Marshal(requests[1].Messages)
	if err != nil || strings.Count(string(messages), "Use the v2 client") != 1 || !strings.Contains(string(messages), "A steer is queued") {
		t.Fatalf("after post: %s (%v)", messages, err)
	}
}

func TestWorkerPostWaitIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := &postingAgent{agentSession: &fakeAgent{}, next: make(chan struct{})}
		// Input from before the question doesn't satisfy a new wait.
		if err := worker.Steer(t.Context(), contract.TurnInput{Text: "old guidance"}); err != nil {
			t.Fatal(err)
		}
		turn, stop := context.WithCancel(t.Context())
		defer stop()
		tool := worker.postTool(turn, func(context.Context, string, string, []string) error { return nil })
		args := json.RawMessage(`{"text":"Need a decision","waitForSteer":true}`)
		start := time.Now()
		result, err := tool.Execute(t.Context(), "ask", args, nil)
		if err != nil || time.Since(start) != 2*time.Minute || !strings.Contains(fmt.Sprint(result.Content), "not approval") {
			t.Fatalf("timeout after %v: %+v %v", time.Since(start), result, err)
		}
		time.AfterFunc(time.Second, stop)
		start = time.Now()
		if _, err := tool.Execute(t.Context(), "again", args, nil); err != context.Canceled || time.Since(start) != time.Second {
			t.Fatalf("stop after %v: %v", time.Since(start), err)
		}
	})
}

// Workflow agents share the box's slots and the advisor takes none; a workflow agent is not capped at 40 tool calls.
func TestWorkflowAgentsTakeTheBoxsSlotsAndTheAdvisorRunsBeside(t *testing.T) {
	hold := make(chan struct{})
	agents, engine := fakeAgents(t, func(f *fakeAgent) { f.hold = hold })
	agents.config.Slots = 1
	agents.box = make(chan struct{}, 1)
	started := func() int {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.started)
	}
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); started() < n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d agents started, want %d", started(), n)
			}
		}
	}
	agents.Turn(workflowTurn("w1", "one"))
	waitFor(1)
	agents.Turn(workflowTurn("w2", "two"))
	agents.Turn(contract.AgentTurn{ID: "adv", Name: "advisor"})
	waitFor(2)
	time.Sleep(100 * time.Millisecond)
	if n := started(); n != 2 {
		t.Fatalf("%d agents run with one slot and the advisor", n)
	}
	close(hold)
	for range 3 {
		engine.wait(t)
	}

	uncapped, engine := fakeAgents(t, func(f *fakeAgent) { f.stopAfter = 60 })
	uncapped.Turn(workflowTurn("long", "many calls"))
	if ended := engine.wait(t); ended.Outcome != contract.TurnCompleted || ended.ToolCalls != 60 {
		t.Fatalf("a workflow agent with 60 calls: %+v", ended)
	}
}

// The built-in tool and the CLI request sent through the shell's DYNA_SOCKET reach agent.post for the same turn.
func TestAgentShellAndToolPostAsTheSameTurn(t *testing.T) {
	work, sockets := t.TempDir(), t.TempDir()
	t.Setenv("DYNA_SOCKET", filepath.Join(work, "parent.sock"))
	shims := filepath.Join(work, "build lock's shims")
	posts := make(chan contract.AgentPostRequest, 2)
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req contract.AgentPostRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/"+string(contract.MethodAgentPost) {
			t.Errorf("%s: %+v, %v", r.URL, req, err)
		}
		posts <- req
		fmt.Fprint(w, `{}`)
	})
	go client.Run(t.Context())
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "post", Input: `{"text":"tool"}`}},
		[]pigtest.Block{{Tool: "bash", Input: `{"command":"echo $DYNA_SOCKET > socket; echo shims=${PATH%%:*}"}`}},
		[]pigtest.Block{{Text: "done"}},
	)
	model.BeforeResponse = func(n int) {
		if n != 3 {
			return
		}
		data, err := os.ReadFile(filepath.Join(work, "socket"))
		if err != nil {
			t.Error(err)
			return
		}
		path := strings.TrimSpace(string(data))
		if filepath.Dir(path) != sockets {
			t.Errorf("expected a turn socket in %s, got %s", sockets, path)
			return
		}
		cli := NewClient(path)
		if _, err := cli.post(t.Context(), contract.MethodPost, []byte(`{"text":"cli"}`)); err != nil {
			t.Error(err)
		}
	}
	agentDir := pigtest.AgentDir(t, model, `{}`)
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	sessions := filepath.Join(agentDir, "sessions")
	engine := newAgentRecorder()
	agents := NewAgents(t.Context(), AgentsConfig{
		Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, toolCall func()) (agentSession, error) {
			shell, err := client.agentShell(ctx, turn, sockets, shims)
			if err != nil {
				return nil, err
			}
			box := agentBox{AgentDir: agentDir, Workdir: work, Core: "core", Shell: shell, Post: func(ctx context.Context, id contract.AgentID, text string, paths []string) error {
				return client.AgentPost(ctx, contract.AgentPostRequest{ID: id, Text: text})
			}}
			return openAgent(ctx, box, models, turn, dir, toolCall)
		},
	})
	turn := workflowTurn("turn-1", "post twice")
	turn.Post = true
	agents.Turn(turn)
	if ended := engine.wait(t); ended.Final != "done" || len(posts) != 2 {
		t.Fatalf("ended %+v with %d posts", ended, len(posts))
	}
	for _, text := range []string{"tool", "cli"} {
		if req := <-posts; req.ID != turn.ID || req.Text != text {
			t.Fatalf("%s posted %+v", text, req)
		}
	}
	testutil.Eventually(t, 5*time.Second, "socket gone after the turn", func() bool {
		entries, err := os.ReadDir(sockets)
		return err == nil && len(entries) == 0
	})
	if got := model.Requests()[2].AllText(); !strings.Contains(got, "shims="+shims) {
		t.Fatalf("the command's output: %s", got)
	}
}

// A workflow agent's name is its run's: two runs with the same name, and a run agent named like the advisor, keep conversations
// of their own, and a name with a slash (a PR's key) makes one folder, which a restarted box keeps.
func TestAWorkflowAgentsNameBelongsToItsRun(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		return []pigtest.Block{{Text: fmt.Sprintf("seen %d messages", len(r.Messages))}}
	}
	agents, engine := pigAgents(t, model, t.TempDir(), nil)
	ask := func(run contract.WorkflowRunID, name string) contract.AgentEndedRequest {
		turn := workflowTurn(contract.AgentID(fmt.Sprintf("%s-%s-%d", run, name, len(model.Requests()))), "hello")
		turn.Run, turn.Name, turn.Persist = run, name, true
		if run == "" {
			turn.Tools = contract.AgentReadOnlyTools
		}
		agents.Turn(turn)
		return engine.wait(t)
	}
	for _, step := range []struct {
		run  contract.WorkflowRunID
		name string
		want string
	}{
		{"", "advisor", "seen 1 messages"},
		{"wf_1", "advisor", "seen 1 messages"},
		{"wf_1", "resident-labs/dyna#2639", "seen 1 messages"},
		{"wf_2", "resident-labs/dyna#2639", "seen 1 messages"},
		{"wf_1", "resident-labs/dyna#2639", "seen 3 messages"},
		{"", "advisor", "seen 3 messages"},
	} {
		if got := ask(step.run, step.name); got.Final != step.want {
			t.Fatalf("%s/%s: %+v, want %q", step.run, step.name, got, step.want)
		}
	}
	files := agents.Files()
	if len(files) != 4 {
		t.Fatalf("files %v", files)
	}
	again := NewAgents(context.Background(), agents.config)
	if kept := again.Files(); !slices.Equal(kept, files) {
		t.Fatalf("a restarted box kept %v of %v", kept, files)
	}
}

// A workflow agent's MCP servers are the room's and GitHub's reads, never the dyna server or GitHub's writes; a read-only agent's
// are GitHub's reads only.
func TestWorkflowAgentsGetTheRoomsServersAndGitHubReads(t *testing.T) {
	read := func(folder string) map[string]pig.MCPServer {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(folder, "mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Servers map[string]pig.MCPServer `json:"mcpServers"`
		}
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		return config.Servers
	}
	dir := t.TempDir()
	all, reads, err := writeWorkflowMCP(dir, map[string]pig.MCPServer{"github": pig.GitHubServer(), "linear": {URL: "http://linear.invalid/mcp", Exposure: "deferred"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(all); len(got) != 2 || got["github"].URL != "http://127.0.0.1:7781/github-read/" || got["linear"].URL != "http://linear.invalid/mcp" {
		t.Fatalf("an agent's servers: %+v", got)
	}
	if got := read(reads); len(got) != 1 || got["github"].URL != "http://127.0.0.1:7781/github-read/" {
		t.Fatalf("a read-only agent's servers: %+v", got)
	}
	// An owner's own server named github is a room server like any other.
	if all, reads, err = writeWorkflowMCP(t.TempDir(), map[string]pig.MCPServer{"github": {URL: "http://own.invalid/mcp"}}); err != nil || reads != "" || read(all)["github"].URL != "http://own.invalid/mcp" {
		t.Fatalf("an owner's github: %v %q", err, reads)
	}
	if all, reads, err = writeWorkflowMCP(t.TempDir(), nil); err != nil || all != "" || reads != "" {
		t.Fatalf("no servers: %q %q %v", all, reads, err)
	}
}
