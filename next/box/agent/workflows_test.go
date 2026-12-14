package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// fakeRunEngine keeps a run's nodes and inbox as the engine's store does, for one run.
type fakeRunEngine struct {
	mu     sync.Mutex
	nodes  map[string]*fakeNode
	order  []string
	items  []*contract.Workflow2Item
	posts  []contract.Workflow2PostRequest
	status []string
	ended  chan contract.Workflow2EndedRequest
	agents int
	steers map[string][]string // sent to a name while it was idle
	kept   map[string][]string // sent to a running node, by key, for its restart
	// starting runs as a node start returns, outside the lock
	starting func(contract.Workflow2NodeStartRequest)
}

type fakeNode struct {
	start  contract.Workflow2NodeStartRequest
	state  contract.Workflow2NodeState
	result string
	agent  contract.AgentID
	starts int
}

func newFakeRunEngine() *fakeRunEngine {
	return &fakeRunEngine{nodes: make(map[string]*fakeNode), ended: make(chan contract.Workflow2EndedRequest, 4), steers: make(map[string][]string), kept: make(map[string][]string)}
}

func (e *fakeRunEngine) Workflow2NodeStart(_ context.Context, req contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.starting != nil {
		defer func() {
			e.mu.Unlock()
			e.starting(req)
			e.mu.Lock()
		}()
	}
	node, ok := e.nodes[req.Key]
	if ok && node.state == contract.Workflow2NodeDone && req.Kind == contract.Workflow2Agent {
		return contract.Workflow2NodeStartResponse{State: node.state, Result: node.result, Agent: node.agent}, nil
	}
	var response contract.Workflow2NodeStartResponse
	if !ok {
		node = &fakeNode{}
		e.nodes[req.Key] = node
		e.order = append(e.order, req.Key)
	}
	response.Restarted = ok && node.state == contract.Workflow2NodeRunning && !(node.start.Queued && !req.Queued)
	if !ok || node.state != contract.Workflow2NodeQueued || req.Queued {
		node.starts++
		e.agents++
		node.agent = contract.AgentID(fmt.Sprintf("agent_%d", e.agents))
	}
	node.start, node.state = req, contract.Workflow2NodeRunning
	if req.Queued {
		node.state = contract.Workflow2NodeQueued
	}
	response.Agent = node.agent
	if response.Restarted && !req.Queued {
		response.Steers = e.kept[req.Key]
	}
	if req.Kind == contract.Workflow2Agent && req.Name != "" && !req.Queued {
		response.Steers = e.steers[req.Name]
		delete(e.steers, req.Name)
	}
	return response, nil
}

func (e *fakeRunEngine) Workflow2NodeEnd(_ context.Context, req contract.Workflow2NodeEndRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	node := e.nodes[req.Key]
	node.state, node.result = req.State, req.Result
	return nil
}

func (e *fakeRunEngine) Workflow2Take(_ context.Context, req contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []contract.Workflow2Item
	for _, item := range e.items {
		switch {
		case req.Retake && item.State == contract.Workflow2ItemTaken:
			out = append(out, *item)
		case !req.Retake && item.State == contract.Workflow2ItemWaiting && len(out) < req.Max:
			item.State = contract.Workflow2ItemTaken
			out = append(out, *item)
		}
	}
	return contract.Workflow2TakeResponse{Items: out}, nil
}

func (e *fakeRunEngine) Workflow2ItemEnd(_ context.Context, req contract.Workflow2ItemEndRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, item := range e.items {
		if item.ID == req.Item {
			item.State, item.Stage, item.Reason = req.State, req.Stage, req.Reason
		}
	}
	return nil
}

func (e *fakeRunEngine) Workflow2Post(_ context.Context, req contract.Workflow2PostRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.posts = append(e.posts, req)
	return nil
}

func (e *fakeRunEngine) Workflow2StatusLine(_ context.Context, req contract.Workflow2StatusLineRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status = append(e.status, req.Text)
	return nil
}

func (e *fakeRunEngine) Workflow2Ended(_ context.Context, req contract.Workflow2EndedRequest) error {
	e.ended <- req
	return nil
}

func (e *fakeRunEngine) send(id contract.WorkflowItemID, key, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.items = append(e.items, &contract.Workflow2Item{ID: id, Key: key, Text: text, State: contract.Workflow2ItemWaiting})
}

func (e *fakeRunEngine) item(id contract.WorkflowItemID) contract.Workflow2Item {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, item := range e.items {
		if item.ID == id {
			return *item
		}
	}
	return contract.Workflow2Item{}
}

// nodeWith finds the node whose prompt or command has text, and says what it is now.
func (e *fakeRunEngine) nodeWith(text string) (string, fakeNode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, key := range e.order {
		if strings.Contains(e.nodes[key].start.Detail, text) {
			return key, *e.nodes[key]
		}
	}
	return "", fakeNode{}
}

func (e *fakeRunEngine) wait(t *testing.T) contract.Workflow2EndedRequest {
	t.Helper()
	select {
	case ended := <-e.ended:
		return ended
	case <-time.After(60 * time.Second):
		t.Fatal("the run never ended")
		return contract.Workflow2EndedRequest{}
	}
}

// deadEngine is the engine as a box that died sees it: nothing it sends arrives.
type deadEngine struct {
	workflowEngine
	mu   sync.Mutex
	dead bool
}

var errBoxGone = errors.New("the box is gone")

func (d *deadEngine) gone() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dead
}

func (d *deadEngine) Workflow2NodeStart(ctx context.Context, req contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, error) {
	if d.gone() {
		return contract.Workflow2NodeStartResponse{}, errBoxGone
	}
	return d.workflowEngine.Workflow2NodeStart(ctx, req)
}

func (d *deadEngine) Workflow2NodeEnd(ctx context.Context, req contract.Workflow2NodeEndRequest) error {
	if d.gone() {
		return errBoxGone
	}
	return d.workflowEngine.Workflow2NodeEnd(ctx, req)
}

func (d *deadEngine) Workflow2Ended(ctx context.Context, req contract.Workflow2EndedRequest) error {
	if d.gone() {
		return errBoxGone
	}
	return d.workflowEngine.Workflow2Ended(ctx, req)
}

// workflowBox is one box running runs: its agents on real PiG sessions against the model, and its workflows.
type workflowBox struct {
	sockets   string
	workflows *Workflows
	ctx       context.Context
	cancel    context.CancelFunc
	work      string
}

func newWorkflowBox(t *testing.T, model *pigtest.Model, engine workflowEngine, work string) *workflowBox {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	agentDir := pigtest.AgentDir(t, model, `{}`)
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	sessions := filepath.Join(agentDir, "sessions")
	sockets, err := os.MkdirTemp("", "dyna-sockets-") // a Unix socket path has a short limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	box := &workflowBox{ctx: ctx, cancel: cancel, work: work, sockets: sockets}
	client := fileClient(t, http.NotFound)
	go client.Run(ctx)
	agents := NewAgents(ctx, AgentsConfig{
		Engine: discardAgentEngine{}, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions, Slots: 4,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
			shell, err := client.agentShell(ctx, turn.ID, box.sockets, filepath.Join(agentDir, "build-lock"))
			if err != nil {
				return nil, err
			}
			return openAgent(ctx, agentBox{AgentDir: agentDir, Workdir: work, Core: "core", Shell: shell}, models, turn, dir, schema, toolCall)
		},
	})
	trees := filepath.Join(t.TempDir(), "runs")
	if err := os.MkdirAll(trees, 0700); err != nil {
		t.Fatal(err)
	}
	workflows := NewWorkflows(WorkflowsConfig{Engine: engine, Agents: agents, Workdir: work, Trees: trees, Slots: 4,
		Upload: func(context.Context, string) (contract.Attachment, error) { return contract.Attachment{}, nil }})
	// Cleanups run last first, so the box's runs have gone, trees cleared, before the folders they write in are removed.
	t.Cleanup(func() {
		cancel()
		workflows.mu.Lock()
		runs := slices.Collect(maps.Values(workflows.runs))
		workflows.mu.Unlock()
		for _, run := range runs {
			select {
			case <-run.gone:
			case <-time.After(30 * time.Second):
				t.Errorf("run %s did not end", run.workflow.Run)
			}
		}
	})
	box.workflows = workflows
	return box
}

type discardAgentEngine struct{}

func (discardAgentEngine) AgentDispatch(_ context.Context, req contract.AgentDispatchRequest) (contract.AgentDispatchResponse, error) {
	return contract.AgentDispatchResponse{Conversation: contract.ConversationStart{Generation: "test"}, Profile: req.Turn.Profile}, nil
}
func (discardAgentEngine) AgentStarted(context.Context, contract.AgentStartedRequest) error {
	return nil
}
func (discardAgentEngine) AgentEnded(context.Context, contract.AgentEndedRequest) error { return nil }

func (b *workflowBox) start(run contract.WorkflowRunID, script string, inbox bool) {
	b.workflows.Start(b.ctx, contract.BoxWorkflow2{Run: run, Name: "test-run", Script: script, Version: 1, Inbox: inbox, Args: `{"topics":["red","green","blue"]}`,
		Profiles: []contract.WorkflowProfile{{Name: "test", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}})
}

// A one-shot run fans out to an agent per topic and a command beside them, then reduces their answers with one more agent, and
// its result reaches the engine.
func TestAWorkflowFansOutAndReduces(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		prompt := r.LastUserText()
		if topic, ok := strings.CutPrefix(prompt, "Describe "); ok {
			return []pigtest.Block{{Text: topic + " is a colour"}}
		}
		if rest, ok := strings.CutPrefix(prompt, "Combine:\n"); ok {
			return []pigtest.Block{{Text: fmt.Sprintf("combined %d answers", strings.Count(rest, "colour"))}}
		}
		return []pigtest.Block{{Text: "unexpected prompt: " + prompt}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_fan", `export const meta = { name: 'fan', profiles: ['test'] }
phase('Describe')
const [answers, listed] = await Promise.all([
  parallel(args.topics.map(topic => () => agent('Describe ' + topic, { label: topic }))),
  exec('echo hello from exec'),
])
status('reducing')
phase('Reduce')
const summary = await agent('Combine:\n' + answers.join('\n'), { label: 'reduce' })
return { summary, exec: listed.stdout.trim(), answers }
`, false)
	ended := engine.wait(t)
	if ended.State != contract.Workflow2Done {
		t.Fatalf("ended %+v", ended)
	}
	var result struct {
		Summary string
		Exec    string
		Answers []string
	}
	if err := json.Unmarshal([]byte(ended.Result), &result); err != nil {
		t.Fatal(err, ended.Result)
	}
	if result.Summary != "combined 3 answers" || result.Exec != "hello from exec" || !slices.Equal(result.Answers, []string{"red is a colour", "green is a colour", "blue is a colour"}) {
		t.Fatalf("result %+v", result)
	}
	key, node := engine.nodeWith("Combine:")
	if key == "" || node.start.Phase != "Reduce" || node.start.Label != "reduce" || node.state != contract.Workflow2NodeDone {
		t.Fatalf("reduce node %+v", node)
	}
	if _, node := engine.nodeWith("echo hello"); node.start.Kind != contract.Workflow2Exec || node.state != contract.Workflow2NodeDone || node.start.Phase != "Describe" {
		t.Fatalf("exec node %+v", node)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.nodes) != 5 || !slices.Equal(engine.status, []string{"reducing"}) {
		t.Fatalf("%d nodes, status %q", len(engine.nodes), engine.status)
	}
}

// A persistent run handles each item that reaches its inbox through a pipeline, posts its result, and ends the item; a stage
// that throws fails only its item. It goes on until stopped.
func TestAPersistentPipelineHandlesItemsAsTheyArrive(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		return []pigtest.Block{{Text: "built: " + strings.TrimPrefix(r.LastUserText(), "Build ")}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	engine.send("wi_1", "first-key", "a flag")
	box.start("wf_pipe", `export const meta = { name: 'builder', profiles: ['test'], inbox: true }
await pipeline(inbox(),
  async function build(spec) {
    if (spec.text === 'explode') throw new Error('cannot build that')
    return agent('Build ' + spec.text)
  },
  (built, spec) => post((spec.key ?? spec.id) + ': ' + built),
)
`, true)
	waitItem := func(id contract.WorkflowItemID, state contract.Workflow2ItemState) contract.Workflow2Item {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if item := engine.item(id); item.State == state {
				return item
			}
			if time.Now().After(deadline) {
				t.Fatalf("item %s is %+v, want %s", id, engine.item(id), state)
			}
		}
	}
	waitItem("wi_1", contract.Workflow2ItemDone)
	engine.send("wi_2", "", "explode")
	engine.send("wi_3", "", "a second flag")
	box.workflows.Items("wf_pipe")
	failed := waitItem("wi_2", contract.Workflow2ItemFailed)
	waitItem("wi_3", contract.Workflow2ItemDone)
	if failed.Stage != "build" || !strings.Contains(failed.Reason, "cannot build that") {
		t.Fatalf("failed item %+v", failed)
	}
	engine.mu.Lock()
	var posts []string
	for _, post := range engine.posts {
		posts = append(posts, post.Text)
	}
	engine.mu.Unlock()
	slices.Sort(posts)
	if !slices.Equal(posts, []string{"first-key: built: a flag", "wi_3: built: a second flag"}) {
		t.Fatalf("posts %q", posts)
	}
	if _, node := engine.nodeWith("Build a flag"); node.start.Item != "wi_1" || node.start.Lane != "first-key" || node.start.Phase != "build" {
		t.Fatalf("node %+v", node.start)
	}
	box.workflows.Stop(contract.Workflow2Stop{Run: "wf_pipe"})
	for deadline := time.Now().Add(10 * time.Second); box.workflows.run("wf_pipe") != nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stopped run is still running")
		}
	}
	select {
	case ended := <-engine.ended:
		t.Fatalf("a stopped run reported its end: %+v", ended)
	default:
	}
}

// When the box restarts mid-run, the new box runs the script again: the agents that finished return their saved results without
// a model call, and the one that was running starts again, told that its first attempt was cut off.
func TestABoxRestartReusesFinishedNodesAndRestartsTheRunningOne(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	asked := map[string]int{}
	model := pigtest.NewModel()
	model.Respond = func(r *http.Request, req pigtest.Request) []pigtest.Block {
		prompt := req.LastUserText()
		topic, _, _ := strings.Cut(strings.TrimPrefix(prompt, "Describe "), "\n")
		mu.Lock()
		asked[topic]++
		first := asked[topic] == 1
		mu.Unlock()
		if topic == "slow" && first {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return []pigtest.Block{{Text: "too late"}}
		}
		if strings.Contains(prompt, "cut off when the box restarted") {
			return []pigtest.Block{{Text: topic + " again"}}
		}
		return []pigtest.Block{{Text: topic + " done"}}
	}
	defer close(release)
	engine := newFakeRunEngine()
	dying := &deadEngine{workflowEngine: engine}
	work := t.TempDir()
	script := `export const meta = { name: 'restart', profiles: ['test'] }
return await parallel(['one', 'two', 'slow'].map(topic => () => agent('Describe ' + topic)))
`
	first := newWorkflowBox(t, model, dying, work)
	first.start("wf_restart", script, false)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, one := engine.nodeWith("Describe one")
		_, two := engine.nodeWith("Describe two")
		mu.Lock()
		slowAsked := asked["slow"]
		mu.Unlock()
		if one.state == contract.Workflow2NodeDone && two.state == contract.Workflow2NodeDone && slowAsked == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first box never got its quick nodes done")
		}
	}
	dying.mu.Lock()
	dying.dead = true
	dying.mu.Unlock()
	first.cancel()

	second := newWorkflowBox(t, model, engine, work)
	second.start("wf_restart", script, false)
	ended := engine.wait(t)
	var result []string
	if err := json.Unmarshal([]byte(ended.Result), &result); ended.State != contract.Workflow2Done || err != nil {
		t.Fatalf("ended %+v %v", ended, err)
	}
	if !slices.Equal(result, []string{"one done", "two done", "slow again"}) {
		t.Fatalf("result %q", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked["one"] != 1 || asked["two"] != 1 || asked["slow"] != 2 {
		t.Fatalf("the model was asked %v", asked)
	}
	if _, slow := engine.nodeWith("Describe slow"); slow.starts != 2 {
		t.Fatalf("the slow node started %d times", slow.starts)
	}
}

// Steering reaches a running agent at its next model request, and an agent's stop throws in the script with who stopped it.
func TestSteeringReachesARunningAgentAndAStopThrows(t *testing.T) {
	working := make(chan struct{})
	steered := make(chan struct{})
	model := pigtest.NewModel()
	var once sync.Once
	model.Respond = func(r *http.Request, req pigtest.Request) []pigtest.Block {
		all := req.AllText()
		switch {
		case strings.Contains(req.LastUserText(), "Wait forever"):
			if strings.Contains(all, "toolu_") {
				<-r.Context().Done()
				return []pigtest.Block{{Text: "stopped"}}
			}
			return []pigtest.Block{{Tool: "bash", Input: `{"command":"true"}`}}
		case strings.Contains(all, "use the blue one"):
			return []pigtest.Block{{Text: "heard: use the blue one"}}
		case strings.Contains(all, "toolu_"):
			// The first call's result: wait here until the steer is queued, so it comes with the next request.
			once.Do(func() { close(working) })
			<-steered
			return []pigtest.Block{{Tool: "bash", Input: `{"command":"true"}`}}
		}
		return []pigtest.Block{{Tool: "bash", Input: `{"command":"true"}`}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_steer", `export const meta = { name: 'steer', profiles: ['test'] }
const heard = await agent('Pick a colour', { label: 'picker' })
let stopped
try { await agent('Wait forever', { label: 'waiter' }) } catch (error) { stopped = error.reason }
return { heard, stopped }
`, false)
	select {
	case <-working:
	case <-time.After(60 * time.Second):
		t.Fatal("the agent never worked")
	}
	key, _ := engine.nodeWith("Pick a colour")
	box.workflows.Steer(context.Background(), contract.Workflow2Steer{Run: "wf_steer", Node: key, Text: "use the blue one"})
	close(steered)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if key, node := engine.nodeWith("Wait forever"); key != "" && node.state == contract.Workflow2NodeRunning && len(model.Requests()) >= 5 {
			box.workflows.Stop(contract.Workflow2Stop{Run: "wf_steer", Node: key, By: "Ari"})
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiter never ran")
		}
	}
	ended := engine.wait(t)
	var result struct{ Heard, Stopped string }
	if err := json.Unmarshal([]byte(ended.Result), &result); err != nil || result.Heard != "heard: use the blue one" || result.Stopped != "stopped by Ari" {
		t.Fatalf("ended %+v", ended)
	}
	if _, node := engine.nodeWith("Wait forever"); node.state != contract.Workflow2NodeStopped {
		t.Fatalf("waiter %+v", node)
	}
}

// A worktree agent writes in a tree of its own on a branch named for the owner's branch and the run; what it left is committed
// and the call returns the branch, commit and files, while the owner's tree stays clean. The tree goes when the run ends and its
// branch stays.
func TestAWorktreeAgentReturnsItsCommittedWork(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@dyna.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@dyna.invalid")
	repo := filepath.Join(t.TempDir(), "repo")
	gitIn(t, filepath.Dir(repo), "init", "-b", "owner-branch", repo)
	writeFile(t, filepath.Join(repo, "shared.txt"), "first\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-m", "start")
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		if strings.Contains(r.AllText(), "toolu_") {
			return []pigtest.Block{{Text: "wrote it"}}
		}
		return []pigtest.Block{{Tool: "write", Input: `{"path":"new.txt","content":"from the agent\n"}`}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, repo)
	box.workflows.config.Branch = "owner-branch"
	box.start("wf_tree", `export const meta = { name: 'tree', profiles: ['test'] }
return await agent('Add a file', { worktree: true })
`, false)
	ended := engine.wait(t)
	var result struct {
		Text, Branch, Commit, Dir string
		Files                     []string
	}
	if err := json.Unmarshal([]byte(ended.Result), &result); err != nil || ended.State != contract.Workflow2Done {
		t.Fatalf("ended %+v %v", ended, err)
	}
	if result.Text != "wrote it" || !strings.HasPrefix(result.Branch, "owner-branch-test-run-") || !slices.Equal(result.Files, []string{"new.txt"}) || gitIn(t, repo, "rev-parse", result.Branch) != result.Commit {
		t.Fatalf("result %+v", result)
	}
	if gitIn(t, repo, "status", "--porcelain") != "" {
		t.Fatal("the agent changed the owner's tree")
	}
	if _, node := engine.nodeWith("Add a file"); node.start.Kind != contract.Workflow2Agent || node.state != contract.Workflow2NodeDone {
		t.Fatalf("node %+v", node)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(result.Dir); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worktree stayed after the run ended")
		}
	}
}

// A named agent keeps its conversation from one call to the next within the run, and what its parent sent the name while it was
// idle, which the engine keeps, goes ahead of its next prompt.
func TestANamedAgentRemembersAndReadsQueuedSteering(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		all := r.AllText()
		switch {
		case strings.Contains(r.LastUserText(), "Second") && strings.Contains(all, "First"):
			return []pigtest.Block{{Text: "I remember the first"}}
		case strings.Contains(r.LastUserText(), "Second"):
			return []pigtest.Block{{Text: "no memory"}}
		}
		return []pigtest.Block{{Text: "first answer"}}
	}
	engine := newFakeRunEngine()
	engine.steers["reviewer"] = []string{"be brief"}
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_named", `export const meta = { name: 'named', profiles: ['test'] }
const first = await agent('First question', { name: 'reviewer' })
const second = await agent('Second question', { name: 'reviewer' })
return [first, second]
`, false)
	ended := engine.wait(t)
	var result []string
	if err := json.Unmarshal([]byte(ended.Result), &result); err != nil || !slices.Equal(result, []string{"first answer", "I remember the first"}) {
		t.Fatalf("ended %+v", ended)
	}
	if first := model.Requests()[0].LastUserText(); !strings.HasPrefix(first, "Your parent sent these while you were idle:\n\nbe brief\n\nFirst question") {
		t.Fatalf("the first prompt: %q", first)
	}
	if strings.Contains(model.Requests()[1].LastUserText(), "be brief") {
		t.Fatal("a stored steer was given twice")
	}
	if _, node := engine.nodeWith("Second question"); node.start.Name != "reviewer" {
		t.Fatalf("node %+v", node.start)
	}
}

// A newer version replaces the script in place: its call of an agent the old version started joins that agent.
func TestANewVersionJoinsTheRunningAgent(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	asked := 0
	model := pigtest.NewModel()
	model.Respond = func(r *http.Request, _ pigtest.Request) []pigtest.Block {
		mu.Lock()
		asked++
		mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return []pigtest.Block{{Text: "slow answer"}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_version", `export const meta = { name: 'v', profiles: ['test'] }
return 'v1: ' + await agent('Describe slow')
`, false)
	for deadline := time.Now().Add(60 * time.Second); len(model.Requests()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent never started")
		}
	}
	box.workflows.Start(box.ctx, contract.BoxWorkflow2{Run: "wf_version", Name: "test-run", Version: 2, Script: `export const meta = { name: 'v', profiles: ['test'] }
return 'v2: ' + await agent('Describe slow')
`, Profiles: []contract.WorkflowProfile{{Name: "test", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}})
	time.Sleep(100 * time.Millisecond)
	close(release)
	ended := engine.wait(t)
	if ended.Result != `"v2: slow answer"` {
		t.Fatalf("ended %+v", ended)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 1 {
		t.Fatalf("the model was asked %d times", asked)
	}
}

// A workflow agent whose socket does not start fails before any model call: it must never reach the session's own socket.
func TestAnAgentWithoutItsSocketFailsBeforeAnyModelCall(t *testing.T) {
	model := pigtest.NewModel()
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.sockets = os.DevNull
	box.start("wf_nosocket", `export const meta = { name: 'n', profiles: ['test'] }
return await agent('anything')
`, false)
	ended := engine.wait(t)
	if ended.State != contract.Workflow2Failed || !strings.Contains(ended.Reason, "CLI socket") || len(model.Requests()) != 0 {
		t.Fatalf("ended %+v after %d model requests", ended, len(model.Requests()))
	}
}

// waitGone waits until the box no longer serves the run.
func (b *workflowBox) waitGone(t *testing.T, run contract.WorkflowRunID) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); b.workflows.run(run) != nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the box still serves %s", run)
		}
	}
}

// A script that fails stops the agents it left running, and a --continue after it runs the new version.
func TestAFailedRunStopsItsAgentsAndContinueRunsTheNewVersion(t *testing.T) {
	waiting := make(chan struct{})
	stopped := make(chan struct{})
	model := pigtest.NewModel()
	model.Respond = func(r *http.Request, req pigtest.Request) []pigtest.Block {
		if strings.Contains(req.LastUserText(), "Wait forever") {
			close(waiting)
			<-r.Context().Done()
			close(stopped)
			return []pigtest.Block{{Text: "too late"}}
		}
		return []pigtest.Block{{Text: "fixed"}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_fail", `export const meta = { name: 'f', profiles: ['test'] }
const waiter = agent('Wait forever')
await exec('test -e `+filepath.Join(box.work, "go")+` || sleep 30')
throw new Error('one side failed')
`, false)
	<-waiting
	writeFile(t, filepath.Join(box.work, "go"), "")
	if ended := engine.wait(t); ended.State != contract.Workflow2Failed || ended.Version != 1 || !strings.Contains(ended.Reason, "one side failed") {
		t.Fatalf("ended %+v", ended)
	}
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent the failed script left running was not stopped")
	}
	box.waitGone(t, "wf_fail")

	box.workflows.Start(box.ctx, contract.BoxWorkflow2{Run: "wf_fail", Name: "test-run", Version: 2, Script: `export const meta = { name: 'f', profiles: ['test'] }
return await agent('Try again')
`, Profiles: []contract.WorkflowProfile{{Name: "test", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}})
	if ended := engine.wait(t); ended.State != contract.Workflow2Done || ended.Version != 2 || ended.Result != `"fixed"` {
		t.Fatalf("the new version ended %+v", ended)
	}
}

// A --continue right after a stop must run its own version, not hand it to the run that is still stopping.
func TestContinueRightAfterStopRunsTheNewVersion(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(*http.Request, pigtest.Request) []pigtest.Block {
		return []pigtest.Block{{Text: "fixed"}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	box.start("wf_stopcont", `export const meta = { name: 's', profiles: ['test'] }
await exec('sleep 30')
`, false)
	time.Sleep(200 * time.Millisecond)
	box.workflows.Stop(contract.Workflow2Stop{Run: "wf_stopcont"})
	box.workflows.Start(box.ctx, contract.BoxWorkflow2{Run: "wf_stopcont", Name: "test-run", Version: 2, Script: `export const meta = { name: 's', profiles: ['test'] }
return await agent('Try again')
`, Profiles: []contract.WorkflowProfile{{Name: "test", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}}})
	for {
		ended := engine.wait(t)
		if ended.Version != 2 {
			continue
		}
		if ended.State != contract.Workflow2Done || ended.Result != `"fixed"` {
			t.Fatalf("the new version ended %+v", ended)
		}
		break
	}
}

// A call made after an await while two items are in flight must name its item; with {item} it runs under that item.
func TestACallAfterAnAwaitNamesItsItem(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		return []pigtest.Block{{Text: "handled " + strings.TrimPrefix(r.LastUserText(), "Handle ")}}
	}
	for _, named := range []bool{false, true} {
		engine := newFakeRunEngine()
		box := newWorkflowBox(t, model, engine, t.TempDir())
		engine.send("wi_a", "", "a")
		engine.send("wi_b", "", "b")
		opts := ""
		if named {
			opts = ", { item: spec }"
		}
		box.start("wf_items", `export const meta = { name: 'items', profiles: ['test'], inbox: true }
await pipeline(inbox(), async function handle(spec) {
  await exec('sleep 0.3')
  return agent('Handle ' + spec.text`+opts+`)
})
`, true)
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			a, b := engine.item("wi_a"), engine.item("wi_b")
			if a.State != contract.Workflow2ItemTaken && a.State != contract.Workflow2ItemWaiting && b.State != contract.Workflow2ItemTaken && b.State != contract.Workflow2ItemWaiting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("items %+v %+v", a, b)
			}
		}
		// Unnamed, the first call fails its item; the other item may then be alone in flight, which makes its call unambiguous.
		failed := 0
		for _, id := range []contract.WorkflowItemID{"wi_a", "wi_b"} {
			item := engine.item(id)
			_, node := engine.nodeWith("Handle " + strings.TrimPrefix(string(id), "wi_"))
			switch {
			case item.State == contract.Workflow2ItemDone && node.start.Item == id:
			case !named && item.State == contract.Workflow2ItemFailed && strings.Contains(item.Reason, "pass {item}"):
				failed++
			default:
				t.Fatalf("named %v: item %+v node %+v", named, item, node.start)
			}
		}
		if !named && failed == 0 {
			t.Fatal("two items in flight, and a call after an await guessed its item")
		}
		box.workflows.Stop(contract.Workflow2Stop{Run: "wf_items"})
		box.waitGone(t, "wf_items")
	}
}

// A for await loop left by a throw leaves its item taken: it was not handled to the end, so a later script takes it again.
func TestAForAwaitThrowLeavesTheItemTaken(t *testing.T) {
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, pigtest.NewModel(), engine, t.TempDir())
	engine.send("wi_1", "", "boom")
	box.start("wf_loop", `export const meta = { name: 'loop', profiles: ['test'], inbox: true }
for await (const spec of inbox()) {
  throw new Error('handling ' + spec.text + ' failed')
}
`, true)
	if ended := engine.wait(t); ended.State != contract.Workflow2Failed || !strings.Contains(ended.Reason, "handling boom failed") {
		t.Fatalf("ended %+v", ended)
	}
	if item := engine.item("wi_1"); item.State != contract.Workflow2ItemTaken {
		t.Fatalf("item %+v", item)
	}
}

// A worktree agent that restarts after its box died gets its tree back on its branch, with the commits it made before, and
// what its parent sent it before.
func TestARestartedWorktreeAgentKeepsItsCommits(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@dyna.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@dyna.invalid")
	repo := filepath.Join(t.TempDir(), "repo")
	gitIn(t, filepath.Dir(repo), "init", "-b", "owner-branch", repo)
	writeFile(t, filepath.Join(repo, "shared.txt"), "first\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-m", "start")
	committed := make(chan struct{})
	model := pigtest.NewModel()
	model.Respond = func(r *http.Request, req pigtest.Request) []pigtest.Block {
		switch {
		case strings.Contains(req.AllText(), "cut off when the box restarted"):
			if !strings.HasPrefix(req.LastUserText(), "Your parent sent these while you worked on this before the box restarted:\n\nuse tabs\n\nAdd files") {
				return []pigtest.Block{{Text: "lost the steer: " + req.LastUserText()}}
			}
			return []pigtest.Block{{Text: "carried on"}}
		case strings.Contains(req.AllText(), "toolu_"):
			close(committed)
			<-r.Context().Done()
			return []pigtest.Block{{Text: "too late"}}
		}
		return []pigtest.Block{{Tool: "bash", Input: `{"command":"echo one > one.txt && git add one.txt && git commit -qm 'first step'"}`}}
	}
	engine := newFakeRunEngine()
	dying := &deadEngine{workflowEngine: engine}
	script := `export const meta = { name: 'tree', profiles: ['test'] }
return await agent('Add files', { worktree: true })
`
	first := newWorkflowBox(t, model, dying, repo)
	first.workflows.config.Branch = "owner-branch"
	first.start("wf_retree", script, false)
	<-committed
	dying.mu.Lock()
	dying.dead = true
	dying.mu.Unlock()
	first.cancel()
	first.waitGone(t, "wf_retree")
	// The engine kept what the first box's agent was sent, and gives it to the restart.
	engine.mu.Lock()
	for key := range engine.nodes {
		engine.kept[key] = []string{"use tabs"}
	}
	engine.mu.Unlock()

	second := newWorkflowBox(t, model, engine, repo)
	second.workflows.config.Branch = "owner-branch"
	second.start("wf_retree", script, false)
	ended := engine.wait(t)
	var result struct {
		Text, Branch string
		Files        []string
	}
	if err := json.Unmarshal([]byte(ended.Result), &result); err != nil || ended.State != contract.Workflow2Done {
		t.Fatalf("ended %+v %v", ended, err)
	}
	if result.Text != "carried on" || !slices.Equal(result.Files, []string{"one.txt"}) || !strings.Contains(gitIn(t, repo, "log", "--format=%s", result.Branch), "first step") {
		t.Fatalf("result %+v", result)
	}
}

// After a reconnect the box stops the runs the engine no longer lists as live, without reporting their end, and keeps the
// ones it lists and those started after the list was asked for.
func TestReconcileStopsRunsTheEngineEnded(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(r *http.Request, _ pigtest.Request) []pigtest.Block {
		<-r.Context().Done()
		return []pigtest.Block{{Text: "stopped"}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	script := `export const meta = { name: 'r', profiles: ['test'] }
return await agent('Wait')
`
	box.start("wf_ended", script, false)
	box.start("wf_live", script, false)
	starts := box.workflows.Starts()
	box.start("wf_new", script, false)
	box.workflows.Reconcile([]contract.Workflow2Run{{Run: "wf_live", State: contract.Workflow2Running}, {Run: "wf_ended", State: contract.Workflow2Done}}, starts)
	box.waitGone(t, "wf_ended")
	if box.workflows.run("wf_live") == nil || box.workflows.run("wf_new") == nil {
		t.Fatal("reconcile stopped a live run")
	}
	select {
	case ended := <-engine.ended:
		t.Fatalf("a stopped run reported its end: %+v", ended)
	default:
	}
}

// The engine channel's connect hook asks for the session's list on a reconnect, not the first connect, and stops the run the
// engine ended while the box was away but not the one it still lists.
func TestReconnectHookStopsRunsTheEngineEnded(t *testing.T) {
	model := pigtest.NewModel()
	asking := make(chan struct{}, 2)
	model.Respond = func(r *http.Request, _ pigtest.Request) []pigtest.Block {
		asking <- struct{}{}
		<-r.Context().Done()
		return []pigtest.Block{{Text: "stopped"}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	script := `export const meta = { name: 'r', profiles: ['test'] }
return await agent('Wait')
`
	box.start("wf_ended", script, false)
	box.start("wf_live", script, false)
	<-asking // both runs' agents are in their turns
	<-asking
	ended := box.workflows.run("wf_ended")
	var asked []contract.Workflow2ListRequest
	list := func(_ context.Context, req contract.Workflow2ListRequest) (contract.Workflow2ListResponse, error) {
		asked = append(asked, req)
		return contract.Workflow2ListResponse{Runs: []contract.Workflow2Run{{Run: "wf_live", State: contract.Workflow2Running}}}, nil
	}
	var channels atomic.Int32
	ctx := context.Background()
	if ReconcileOnReconnect(ctx, true, &channels, box.workflows, "s_1", list) != nil || ReconcileOnReconnect(ctx, false, &channels, box.workflows, "s_1", list) != nil {
		t.Fatal("the first connect, or a disconnect, checked the list")
	}
	if box.workflows.run("wf_ended") == nil {
		t.Fatal("the first connect stopped a run")
	}
	done := ReconcileOnReconnect(ctx, true, &channels, box.workflows, "s_1", list)
	if done == nil {
		t.Fatal("a reconnect did not check the list")
	}
	<-done
	box.waitGone(t, "wf_ended")
	<-ended.gone // its folders are cleared before the test's are removed
	if box.workflows.run("wf_live") == nil {
		t.Fatal("the reconnect stopped a run the engine lists")
	}
	if len(asked) != 1 || asked[0].Session != "s_1" {
		t.Fatalf("asked %+v", asked)
	}
}

// A steer that comes while a node is starting, before its agent's turn holds its slots, goes ahead of the agent's prompt.
func TestASteerWhileANodeStartsReachesItsAgent(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		return []pigtest.Block{{Text: "heard: " + r.LastUserText()}}
	}
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, model, engine, t.TempDir())
	var once sync.Once
	engine.starting = func(req contract.Workflow2NodeStartRequest) {
		once.Do(func() {
			box.workflows.Steer(context.Background(), contract.Workflow2Steer{Run: "wf_early", Node: req.Key, Text: "use the blue one"})
		})
	}
	box.start("wf_early", `export const meta = { name: 'early', profiles: ['test'] }
return await agent('Pick a colour')
`, false)
	ended := engine.wait(t)
	if ended.State != contract.Workflow2Done || !strings.Contains(ended.Result, "Your parent adds: use the blue one") {
		t.Fatalf("ended %+v", ended)
	}
}

// An {item} that is not in flight is refused, so a call is never filed under an item that has ended or never came.
func TestAnItemNotInFlightIsRefused(t *testing.T) {
	engine := newFakeRunEngine()
	box := newWorkflowBox(t, pigtest.NewModel(), engine, t.TempDir())
	engine.send("wi_1", "", "a")
	box.start("wf_stray", `export const meta = { name: 'stray', profiles: ['test'], inbox: true }
await pipeline(inbox(), async function handle(spec) {
  return agent('Handle ' + spec.text, { item: 'wi_gone' })
})
`, true)
	for deadline := time.Now().Add(30 * time.Second); engine.item("wi_1").State != contract.Workflow2ItemFailed; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("item %+v", engine.item("wi_1"))
		}
	}
	if item := engine.item("wi_1"); !strings.Contains(item.Reason, "wi_gone, which is not in flight") {
		t.Fatalf("item %+v", item)
	}
	box.workflows.Stop(contract.Workflow2Stop{Run: "wf_stray"})
	box.waitGone(t, "wf_stray")
}

func (discardAgentEngine) AgentControl(context.Context, contract.AgentControlRequest) error {
	return nil
}
