package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/codemode"
	"github.com/resident-labs/dyna/contract"
)

// Workflows v2: each live run of the session is a script in a QuickJS VM of its own in this process, whose agent() calls are
// in-box agents and whose exec() calls are commands in the box. The engine keeps the run, its nodes and its inbox. A node that
// finished returns its saved result when the script runs again (the box restarted, or the owner gave it a new version), and one
// whose agent still runs in this box is joined.

const (
	stepTimeout   = 5 * time.Hour // default for agents and commands
	stepNameRunes = 80
	// workflowScriptMemory bounds one script's VM. A script holds the results of its calls, which are at most a megabyte each.
	workflowScriptMemory = 256 << 20
	// workflowAPI is the names of the script API, which workflows_prelude.js builds and the script's own scope declares.
	workflowAPI = "args, phase, log, console, status, agent, exec, post, inbox, parallel, pipeline, run, merge, serve, workflow, state"
	// inboxPoll is how often a script waiting on an empty inbox asks again, in case a nudge was lost with the connection.
	inboxPoll = 30 * time.Second
	// detailBytes bounds the prompt or command a node keeps for the drawer.
	detailBytes = 64 << 10
)

//go:embed workflows_prelude.js
var workflowPrelude string

// workflowEngine is what runs need from the box socket.
type workflowEngine interface {
	Workflow2NodeStart(context.Context, contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, error)
	Workflow2NodeEnd(context.Context, contract.Workflow2NodeEndRequest) error
	Workflow2Take(context.Context, contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, error)
	Workflow2ItemEnd(context.Context, contract.Workflow2ItemEndRequest) error
	Workflow2Post(context.Context, contract.Workflow2PostRequest) error
	Workflow2StatusLine(context.Context, contract.Workflow2StatusLineRequest) error
	Workflow2Ended(context.Context, contract.Workflow2EndedRequest) error
}

// WorkflowsConfig is what a box hands its runs.
type WorkflowsConfig struct {
	Engine  workflowEngine
	Agents  *Agents
	Workdir string // the owner's working tree
	Branch  string // the owner's branch, which names worktree branches
	Trees   string // where worktrees go, a folder per run: /box/work/.runs
	Upload  func(context.Context, string) (contract.Attachment, error)
	// Builds is the box's build lock, which exec() takes, and Shims the folder of its shims, which leads agents' PATH. Nil
	// leaves both out.
	Builds *buildLock
	Shims  string
	// Socket serves the run's CLI socket, for the dyna command in its agents' shells, until ctx ends, and returns its path. Nil
	// serves none.
	Socket func(ctx context.Context, run contract.WorkflowRunID) (string, error)
	// Slots is how many inbox items a pipeline handles at once: the box's agent slots.
	Slots int
}

// Workflows runs the session's live v2 runs.
type Workflows struct {
	config WorkflowsConfig
	repo   sync.Mutex // the changes to the repository that all worktrees share

	mu     sync.Mutex
	runs   map[contract.WorkflowRunID]*workflowRun
	starts uint64 // runs started so far, which numbers each run
}

func NewWorkflows(config WorkflowsConfig) *Workflows {
	return &Workflows{config: config, runs: make(map[contract.WorkflowRunID]*workflowRun)}
}

// workflowRun is one live run in this box.
type workflowRun struct {
	w      *Workflows
	ctx    context.Context // ends with the run
	cancel context.CancelFunc
	shell  string // what runs ahead of its agents' commands
	nudge  chan struct{}
	seq    uint64        // its number among the box's runs
	prev   *workflowRun  // a run of the same ID this one replaced, which it waits out
	gone   chan struct{} // closed once its nodes have ended and its trees are cleared
	// working counts its nodes' work, which a call that stops waiting for (its script stopped) leaves running until it ends.
	working sync.WaitGroup

	mu       sync.Mutex
	done     bool                  // its script has left its loop: a newer version needs a run of its own
	workflow contract.BoxWorkflow2 // the newest version
	newer    chan struct{}         // closed when a newer version replaces the one running
	nodes    map[string]*runningNode
	trees    []string
}

// runningNode is one node this box runs. A call with its key waits for its reply.
type runningNode struct {
	done      chan struct{}
	reply     scriptReply
	agent     contract.AgentID
	name      string
	steerable bool // an agent node, which steers reach; an exec node has no one to read them
	cancel    context.CancelFunc
	stopped   string   // who stopped it
	started   bool     // its agent's turn holds its slots: a steer reaches it from now on
	held      []string // steers that came before, for the start of its prompt
}

// scriptCall is one call from a script.
type scriptCall struct {
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload"`
	Opts    json.RawMessage `json:"opts"`
	Label   string          `json:"label"`
	Phase   string          `json:"phase"`
	Lane    string          `json:"lane"`
	Item    string          `json:"item"`
}

type scriptReply struct {
	Value   any    `json:"value,omitempty"`
	Error   string `json:"error,omitempty"`
	Label   string `json:"label,omitempty"`
	RawText string `json:"rawText,omitempty"`
}

// Start starts a run, or gives a run this box runs a newer version, which replaces its script in place: nodes it started keep
// running, and the new script's calls join them.
func (w *Workflows) Start(ctx context.Context, workflow contract.BoxWorkflow2) {
	w.mu.Lock()
	defer w.mu.Unlock()
	old := w.runs[workflow.Run]
	if old != nil {
		old.mu.Lock()
		defer old.mu.Unlock()
		if workflow.Version <= old.workflow.Version {
			return
		}
		if !old.done && old.ctx.Err() == nil {
			old.workflow = workflow
			close(old.newer)
			old.newer = make(chan struct{})
			return
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	w.starts++
	run := &workflowRun{w: w, ctx: runCtx, cancel: cancel, nudge: make(chan struct{}, 1), seq: w.starts, prev: old, gone: make(chan struct{}), workflow: workflow, newer: make(chan struct{}), nodes: make(map[string]*runningNode)}
	w.runs[workflow.Run] = run
	go run.serve()
}

// Steer gives text to the run's running node, its running agent of a name, or every
// running agent of the run.
func (w *Workflows) Steer(ctx context.Context, steer contract.Workflow2Steer) {
	run := w.run(steer.Run)
	if run == nil {
		return
	}
	run.mu.Lock()
	var targets []contract.AgentID
	for key, node := range run.nodes {
		if !node.steerable || key != steer.Node && (steer.Name == "" || node.name != steer.Name) && (steer.Node != "" || steer.Name != "") {
			continue
		}
		// A node still starting holds the steer until its turn does, so it is never lost in between.
		if node.started {
			targets = append(targets, node.agent)
		} else {
			node.held = append(node.held, steer.Text)
		}
	}
	run.mu.Unlock()
	for _, agent := range targets {
		w.config.Agents.Steer(ctx, agent, steer.Text)
	}
}

// Stop stops a run, or one of its nodes, whose call then throws "stopped by" who stopped it.
func (w *Workflows) Stop(stop contract.Workflow2Stop) {
	run := w.run(stop.Run)
	if run == nil {
		return
	}
	if stop.Node == "" {
		run.cancel()
		return
	}
	run.mu.Lock()
	node := run.nodes[stop.Node]
	if node != nil {
		node.stopped = cmp.Or(stop.By, "the owner")
	}
	run.mu.Unlock()
	if node != nil {
		node.cancel()
	}
}

// Items tells the run that items wait in its inbox.
func (w *Workflows) Items(id contract.WorkflowRunID) {
	if run := w.run(id); run != nil {
		select {
		case run.nudge <- struct{}{}:
		default:
		}
	}
}

func (w *Workflows) run(id contract.WorkflowRunID) *workflowRun {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.runs[id]
}

// serve runs the newest version of the run's script until it ends or the run stops, and then clears the run's trees.
func (r *workflowRun) serve() {
	id := r.workflow.Run
	defer close(r.gone)
	// Leaving the loop stops the run's agents at once, and marks it done, so a --continue starts a run of its own.
	leave := func() {
		r.mu.Lock()
		r.done = true
		r.mu.Unlock()
		r.cancel()
	}
	// The run leaves the box's list only once its trees are cleared, and once the run it replaced has gone too.
	defer func() {
		leave()
		r.working.Wait() // an agent still ending writes in its tree and session folder
		r.clearTrees()
		if r.prev != nil {
			<-r.prev.gone
		}
		r.w.mu.Lock()
		if r.w.runs[id] == r {
			delete(r.w.runs, id)
		}
		r.w.mu.Unlock()
	}()
	if r.prev != nil {
		// The run it replaces has stopped; its trees go before this one adds the same ones again.
		select {
		case <-r.prev.gone:
		case <-r.ctx.Done():
			return
		}
		r.prev = nil
	}
	var env []string
	if r.w.config.Socket != nil {
		// Without its own socket an agent's dyna command would reach the session's, with all its authority: the run fails instead.
		path, err := r.w.config.Socket(r.ctx, id)
		if err != nil {
			if err := r.w.config.Engine.Workflow2Ended(context.WithoutCancel(r.ctx), contract.Workflow2EndedRequest{Run: id, Version: r.current().Version, State: contract.Workflow2Failed, Reason: "the run's CLI socket did not start: " + err.Error()}); err != nil {
				log.Printf("workflow %s ended: %v", id, err)
			}
			return
		}
		env = append(env, "DYNA_SOCKET="+shellQuote(path))
	}
	if r.w.config.Builds != nil {
		env = append(env, `PATH=`+shellQuote(r.w.config.Shims)+`:"$PATH"`)
	}
	if len(env) > 0 {
		r.mu.Lock()
		r.shell = "export " + strings.Join(env, " ")
		r.mu.Unlock()
	}
	var nodes sync.WaitGroup
	defer nodes.Wait()
	defer leave() // before the wait: an ended script stops the nodes it left running
	for {
		r.mu.Lock()
		workflow, newer := r.workflow, r.newer
		r.mu.Unlock()
		vm, stop := context.WithCancel(r.ctx)
		go func() {
			select {
			case <-newer:
				stop()
			case <-vm.Done():
			}
		}()
		value, failure, err := r.execute(vm, &nodes, workflow)
		stop()
		// Done is set with the check for a newer version, so a version that Start gives this run is never dropped.
		r.mu.Lock()
		replaced := r.newer != newer
		r.done = !replaced
		r.mu.Unlock()
		if replaced {
			log.Printf("workflow %s: running version %d", id, r.current().Version)
			continue
		}
		if r.ctx.Err() != nil {
			return // stopped: the engine has ended the run
		}
		ended := contract.Workflow2EndedRequest{Run: id, Version: workflow.Version, State: contract.Workflow2Done, Result: value}
		switch {
		case err != nil:
			ended.State, ended.Result, ended.Reason = contract.Workflow2Failed, "", err.Error()
		case failure != nil:
			ended.State, ended.Result, ended.Reason = contract.Workflow2Failed, "", failure.Report
		}
		if err := r.w.config.Engine.Workflow2Ended(context.WithoutCancel(r.ctx), ended); err != nil {
			log.Printf("workflow %s ended: %v", id, err)
		}
		return
	}
}

func (r *workflowRun) current() contract.BoxWorkflow2 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workflow
}

// execution is one run of one version of the script.
type execution2 struct {
	mu       sync.Mutex
	seen     map[string]int // calls to each key hash
	retaken  bool
	workflow contract.BoxWorkflow2
}

// execute runs one version in a VM of its own until the script ends or vm does. Nodes run on the run's context, so a new
// version joins them.
func (r *workflowRun) execute(vm context.Context, nodes *sync.WaitGroup, workflow contract.BoxWorkflow2) (string, *scriptFailure, error) {
	exe := &execution2{seen: make(map[string]int), workflow: workflow}
	globals := []codemode.Tool{
		{Name: "dyna.call", Execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var call scriptCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return nil, err
			}
			replied := make(chan scriptReply, 1)
			nodes.Go(func() { replied <- r.handle(vm, exe, call) })
			select {
			case reply := <-replied:
				return json.Marshal(reply)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		{Name: "dyna.send", Execute: func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var call scriptCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return nil, err
			}
			text := finalText(call.Payload)
			switch call.Op {
			case "log":
				log.Printf("workflow %s: %s", workflow.Run, text)
			case "status":
				if err := r.w.config.Engine.Workflow2StatusLine(vm, contract.Workflow2StatusLineRequest{Run: workflow.Run, Text: text}); err != nil {
					log.Printf("workflow %s status: %v", workflow.Run, err)
				}
			}
			return nil, nil
		}},
	}
	args := cmp.Or(workflow.Args, "null")
	argsLiteral, _ := json.Marshal(args)
	slots := 0
	if workflow.Inbox {
		slots = max(1, r.w.config.Slots)
	}
	value, failure, err := runScriptVM(vm, workflow.Script, workflowAPI, workflowPrelude, []string{"dyna.call", "dyna.send", string(argsLiteral), strconv.Itoa(slots)}, workflowScriptMemory, globals)
	if err != nil || failure != nil {
		return "", failure, err
	}
	var end struct {
		Value   string         `json:"value"`
		Failure *scriptFailure `json:"failure"`
	}
	if err := json.Unmarshal(value, &end); err != nil {
		return "", nil, err
	}
	return end.Value, end.Failure, nil
}

func (r *workflowRun) handle(vm context.Context, exe *execution2, call scriptCall) scriptReply {
	switch call.Op {
	case "agent":
		return r.agentCall(vm, exe, call)
	case "exec":
		return r.execCall(vm, exe, call)
	case "take":
		items, err := r.take(vm, exe)
		if err != nil {
			return scriptReply{Error: err.Error()}
		}
		return scriptReply{Value: items}
	case "item_end":
		var end struct {
			Item   contract.WorkflowItemID     `json:"item"`
			State  contract.Workflow2ItemState `json:"state"`
			Stage  string                      `json:"stage"`
			Reason string                      `json:"reason"`
		}
		if err := json.Unmarshal(call.Payload, &end); err != nil {
			return scriptReply{Error: err.Error()}
		}
		// The item's end outlives the version that handled it: its handling is over either way.
		if err := r.w.config.Engine.Workflow2ItemEnd(context.WithoutCancel(vm), contract.Workflow2ItemEndRequest{Run: exe.workflow.Run, Item: end.Item, State: end.State, Stage: end.Stage, Reason: end.Reason}); err != nil {
			return scriptReply{Error: err.Error()}
		}
		return scriptReply{Value: nil}
	case "post":
		return r.postCall(vm, exe, call)
	}
	return scriptReply{Error: "unknown script call " + call.Op}
}

// key is a node's cache key: a hash of what it is, never of when it ran, plus how many identical calls this execution made
// before it. A call that belongs to an inbox item hashes the item too, so no key repeats across items.
func (exe *execution2) key(kind contract.Workflow2NodeKind, payload, opts json.RawMessage, profile contract.ProfileName, item string) string {
	canonical := func(raw json.RawMessage) any {
		var value any
		_ = json.Unmarshal(raw, &value)
		return value
	}
	data, _ := json.Marshal([]any{kind, canonical(payload), canonical(opts), profile, item})
	sum := sha256.Sum256(data)
	key := hex.EncodeToString(sum[:])
	exe.mu.Lock()
	ordinal := exe.seen[key]
	exe.seen[key]++
	exe.mu.Unlock()
	if ordinal > 0 {
		sum = sha256.Sum256(fmt.Appendf(nil, "%s#%d", key, ordinal))
		key = hex.EncodeToString(sum[:])
	}
	return key
}

// node runs a node once in this box: a call whose key a node of this box runs joins it, and any other runs work. Work runs on
// the run's context, so it outlives the version that started it.
func (r *workflowRun) node(vm context.Context, key, label, name string, steerable bool, work func(context.Context, *runningNode) scriptReply) scriptReply {
	r.mu.Lock()
	if joined, ok := r.nodes[key]; ok {
		r.mu.Unlock()
		select {
		case <-joined.done:
			return joined.reply
		case <-vm.Done():
			return scriptReply{Error: "the script stopped", Label: label}
		}
	}
	ctx, cancel := context.WithCancel(r.ctx)
	own := &runningNode{done: make(chan struct{}), name: name, steerable: steerable, cancel: cancel}
	r.nodes[key] = own
	r.mu.Unlock()
	r.working.Go(func() {
		own.reply = work(ctx, own)
		cancel()
		r.mu.Lock()
		delete(r.nodes, key)
		r.mu.Unlock()
		close(own.done)
	})
	select {
	case <-own.done:
		return own.reply
	case <-vm.Done():
		return scriptReply{Error: "the script stopped", Label: label}
	}
}

type agentCallOpts struct {
	Profile  contract.ProfileName `json:"profile"`
	Schema   json.RawMessage      `json:"schema"`
	Name     string               `json:"name"`
	Worktree json.RawMessage      `json:"worktree"` // true, or {base}
	Cwd      string               `json:"cwd"`
	ReadOnly bool                 `json:"readOnly"`
	Timeout  int                  `json:"timeout"` // seconds
}

// labelOf is a node's label: the script's, or the start of its prompt or command.
func labelOf(label, detail string) string {
	if label != "" {
		return truncateRunes(label, 256)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(detail), "\n")
	return truncateRunes(line, stepNameRunes)
}

func truncateRunes(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n])
	}
	return text
}

func truncateBytes(text string, n int) string {
	if len(text) <= n {
		return text
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func (r *workflowRun) agentCall(vm context.Context, exe *execution2, call scriptCall) scriptReply {
	var prompt string
	_ = json.Unmarshal(call.Payload, &prompt)
	var opts agentCallOpts
	refused := strictOpts(orEmpty(call.Opts), &opts)
	label := labelOf(call.Label, prompt)
	if refused != nil {
		return scriptReply{Error: "agent options: " + refused.Error(), Label: label}
	}
	var base string
	worktree := false
	if len(opts.Worktree) > 0 && string(opts.Worktree) != "false" && string(opts.Worktree) != "null" {
		var tree struct {
			Base string `json:"base"`
		}
		if string(opts.Worktree) != "true" {
			if err := strictOpts(opts.Worktree, &tree); err != nil {
				return scriptReply{Error: "worktree is true or {base: COMMIT}", Label: label}
			}
		}
		worktree, base = true, tree.Base
	}
	profiles := exe.workflow.Profiles
	index := slices.IndexFunc(profiles, func(p contract.WorkflowProfile) bool { return opts.Profile == "" || p.Name == opts.Profile })
	if index < 0 {
		return scriptReply{Error: fmt.Sprintf("profile %q is not in this workflow's meta.profiles", opts.Profile), Label: label}
	}
	profile := profiles[index]
	if profile.Unavailable {
		return scriptReply{Error: fmt.Sprintf("profile %q is not available now", profile.Name), Label: label}
	}
	key := exe.key(contract.Workflow2Agent, call.Payload, call.Opts, profile.Name, call.Item)
	return r.node(vm, key, label, opts.Name, true, func(ctx context.Context, own *runningNode) scriptReply {
		run := exe.workflow
		start := contract.Workflow2NodeStartRequest{Run: run.Run, Key: key, Kind: contract.Workflow2Agent, Label: label, Phase: call.Phase, Lane: call.Lane, Item: contract.WorkflowItemID(call.Item), Name: opts.Name, Profile: profile.Name, Detail: truncateBytes(prompt, detailBytes), Queued: !r.w.config.Agents.SlotFree(profile)}
		started, err := r.w.config.Engine.Workflow2NodeStart(ctx, start)
		if err != nil {
			return scriptReply{Error: err.Error(), Label: label}
		}
		if started.State == contract.Workflow2NodeDone {
			return scriptReply{Value: json.RawMessage(cmp.Or(started.Result, "null"))}
		}
		r.mu.Lock()
		own.agent = started.Agent
		r.mu.Unlock()
		end := contract.Workflow2NodeEndRequest{Run: run.Run, Key: key, State: contract.Workflow2NodeFailed}
		reply := r.runAgent(ctx, own, run, profile, key, label, prompt, opts, worktree, base, started, start, &end)
		if reply.Error != "" {
			end.Reason, end.RawText = reply.Error, truncateBytes(reply.RawText, stepResultBytes)
			if own.stopped != "" {
				end.State = contract.Workflow2NodeStopped
			}
		} else {
			data, err := json.Marshal(reply.Value)
			switch {
			case err != nil:
				reply, end.Reason = scriptReply{Error: err.Error(), Label: label}, err.Error()
			case len(data) > stepResultBytes:
				reply = scriptReply{Error: fmt.Sprintf("the result is %d bytes, over the limit of %d; ask the agent to write it to a file and return the path", len(data), stepResultBytes), Label: label}
				end.Reason = reply.Error
			default:
				end.State, end.Result = contract.Workflow2NodeDone, string(data)
			}
		}
		if err := r.w.config.Engine.Workflow2NodeEnd(context.WithoutCancel(ctx), end); err != nil {
			log.Printf("workflow %s node %s end: %v", run.Run, key[:12], err)
		}
		return reply
	})
}

// runAgent runs an agent node's turn, in a worktree when it asks for one, and fills in what its node's end reports.
func (r *workflowRun) runAgent(ctx context.Context, own *runningNode, run contract.BoxWorkflow2, profile contract.WorkflowProfile, key, label, prompt string, opts agentCallOpts, worktree bool, base string, started contract.Workflow2NodeStartResponse, start contract.Workflow2NodeStartRequest, end *contract.Workflow2NodeEndRequest) scriptReply {
	fail := func(reason string) scriptReply { return scriptReply{Error: reason, Label: label} }
	dir := r.w.config.Workdir
	if opts.Cwd != "" {
		dir = opts.Cwd
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(r.w.config.Workdir, dir)
		}
	}
	var branch string
	if worktree {
		var err error
		if base == "" {
			if base, err = runGit(ctx, r.w.config.Workdir, "", "rev-parse", "HEAD"); err != nil {
				return fail("worktree: true needs a git repository in the owner's working tree: " + err.Error())
			}
		}
		dir = filepath.Join(r.w.config.Trees, string(run.Run), key[:12])
		branch = cmp.Or(r.w.config.Branch, "workflow") + "-" + run.Name + "-" + key[:8]
		r.w.repo.Lock()
		_, inTree := os.Stat(filepath.Join(dir, ".git"))
		_, onBranch := runGit(ctx, r.w.config.Workdir, "", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		switch {
		case started.Restarted && inTree == nil && onBranch == nil:
			// A restarted agent carries on in its tree, with what the earlier attempt left there.
		case started.Restarted && onBranch == nil:
			// Its tree went but its branch stayed: the tree comes back on the branch, keeping its commits.
			dropWorktree(ctx, r.w.config.Workdir, dir)
			_, err = runGit(ctx, r.w.config.Workdir, "", "worktree", "add", dir, branch)
		default:
			err = addWorktree(ctx, r.w.config.Workdir, dir, branch, base)
		}
		r.w.repo.Unlock()
		if err != nil {
			return fail("worktree: " + err.Error())
		}
		r.mu.Lock()
		r.trees = append(r.trees, dir)
		r.mu.Unlock()
	}
	// The runner keys an agent by its run and name, so a name needs no run in it.
	name := cmp.Or(opts.Name, "node-"+key[:16])
	tools := contract.AgentTools
	if opts.ReadOnly {
		tools = contract.AgentReadOnlyTools
	}
	timeout := stepTimeout
	if opts.Timeout > 0 {
		timeout = time.Duration(opts.Timeout) * time.Second
	}
	var notes []string
	if started.Restarted {
		if opts.Name != "" {
			notes = append(notes, "Your box restarted while you worked on this; your conversation is as it was. Carry on from where it ends.")
		} else {
			notes = append(notes, "An earlier attempt at this task was cut off when the box restarted; files it changed may still be there.")
		}
	}
	if len(notes) > 0 {
		prompt += "\n\n" + strings.Join(notes, "\n\n")
	}
	// What the parent sent goes ahead of the prompt: to a restarted node, what it was sent before the restart; to a named agent,
	// what its name was sent while it was idle. A queued node gets them when it starts.
	idle := func(now contract.Workflow2NodeStartResponse) string {
		switch {
		case len(now.Steers) == 0:
			return ""
		case now.Restarted:
			return "Your parent sent these while you worked on this before the box restarted:\n\n" + strings.Join(now.Steers, "\n\n")
		}
		return "Your parent sent these while you were idle:\n\n" + strings.Join(now.Steers, "\n\n")
	}
	if !start.Queued {
		if ahead := idle(started); ahead != "" {
			prompt = ahead + "\n\n" + prompt
		}
	}
	turn := contract.AgentTurn{ID: started.Agent, Name: name, Profile: profile, Tools: slices.Clone(tools), Instructions: workflowAgentInstructions(run, opts, dir, branch, timeout), Persist: opts.Name != "", Prompt: prompt,
		Dir: dir, Schema: opts.Schema, Post: true, Run: run.Run, Node: key, TimeoutMS: timeout.Milliseconds()}
	ended := r.w.config.Agents.Do(ctx, turn, func() string {
		var ahead []string
		if start.Queued {
			start.Queued = false
			now, err := r.w.config.Engine.Workflow2NodeStart(ctx, start)
			if err != nil {
				log.Printf("workflow %s node %s start: %v", run.Run, key[:12], err)
			}
			if text := idle(now); text != "" {
				ahead = append(ahead, text)
			}
		}
		r.mu.Lock()
		own.started = true
		for _, text := range own.held {
			ahead = append(ahead, "Your parent adds: "+text)
		}
		own.held = nil
		r.mu.Unlock()
		return strings.Join(ahead, "\n\n")
	})
	end.Usage, end.ToolCalls = ended.Usage, ended.ToolCalls
	r.mu.Lock()
	stopped := own.stopped
	r.mu.Unlock()
	switch {
	case stopped != "":
		return scriptReply{Error: "stopped by " + stopped, Label: label, RawText: cmp.Or(ended.RawText, ended.Final)}
	case ended.Outcome != contract.TurnCompleted:
		return scriptReply{Error: cmp.Or(ended.Error, "the agent's turn "+string(ended.Outcome)), Label: label, RawText: cmp.Or(ended.RawText, ended.Final)}
	case len(opts.Schema) == 0 && ended.Final == "":
		return fail("the agent ended with no text")
	}
	var value any = ended.Final
	if len(opts.Schema) > 0 {
		value = ended.Result
	}
	if !worktree {
		return scriptReply{Value: value}
	}
	commit, files, err := commitLeftovers(context.WithoutCancel(ctx), dir, base, label)
	if err != nil {
		return fail("the agent's work was not committed in its worktree: " + err.Error())
	}
	end.Branch, end.Commit = branch, commit
	result := map[string]any{"branch": branch, "commit": commit, "files": files, "dir": dir}
	if len(opts.Schema) > 0 {
		result["output"] = value
	} else {
		result["text"] = value
	}
	return scriptReply{Value: result}
}

// workflowAgentInstructions is a workflow agent's role, after the prompt every agent shares.
func workflowAgentInstructions(run contract.BoxWorkflow2, opts agentCallOpts, dir, branch string, timeout time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Your role: workflow agent\n\nYou are an agent of the workflow run %q, which your parent session started in its own box. You work in that box as your parent: the same files, git and accounts, with no identity of your own, so change only what your task needs.\n\n", run.Name)
	switch {
	case branch != "":
		fmt.Fprintf(&b, "You work in your own worktree, %s, on the branch %s. Commit there as you go; when you finish, the box commits whatever you left. Nothing is pushed for you: push the branch yourself only when your task says so.\n\n", dir, branch)
	case opts.ReadOnly:
		fmt.Fprintf(&b, "You can read files but not change them. You start in %s.\n\n", dir)
	default:
		fmt.Fprintf(&b, "You work in %s, which your parent and other agents may be changing at the same time: touch only the files your task is about.\n\n", dir)
	}
	b.WriteString("The post tool reaches your parent as an input that wakes it; use it only for something it needs before you finish. The dyna command in your shell can post and read, nothing else.\n\n")
	if len(opts.Schema) > 0 {
		b.WriteString("The workflow script reads only your StructuredOutput call.\n\n")
	} else {
		b.WriteString("Your final text goes to the workflow script that called you, verbatim, and no person reads it: make it the literal result (data, JSON or text) with no confirmation such as \"Done.\"; asked for JSON, give the raw JSON alone, without fences or prose.\n\n")
	}
	fmt.Fprintf(&b, "Write large outputs to files and return their paths. You started at %s and have %s; past that you are stopped.", time.Now().UTC().Format(time.RFC3339), timeout)
	return b.String()
}

type execCallOpts struct {
	commandOpts
	Lane string `json:"lane"` // removed by the prelude; here so that strict decoding accepts a stray one
}

func (r *workflowRun) execCall(vm context.Context, exe *execution2, call scriptCall) scriptReply {
	var argv []string
	var script string
	if json.Unmarshal(call.Payload, &script) == nil {
		argv = []string{"sh", "-c", script}
	} else if err := json.Unmarshal(call.Payload, &argv); err != nil {
		argv = nil
	}
	detail := cmp.Or(script, strings.Join(argv, " "))
	label := labelOf(call.Label, detail)
	var opts execCallOpts
	if err := strictOpts(orEmpty(call.Opts), &opts); err != nil {
		return scriptReply{Error: "exec options: " + err.Error(), Label: label}
	}
	if len(argv) == 0 {
		return scriptReply{Error: "exec takes a string or a list of strings", Label: label}
	}
	key := exe.key(contract.Workflow2Exec, call.Payload, call.Opts, "", call.Item)
	return r.node(vm, key, label, "", false, func(ctx context.Context, own *runningNode) scriptReply {
		run := exe.workflow.Run
		if _, err := r.w.config.Engine.Workflow2NodeStart(ctx, contract.Workflow2NodeStartRequest{Run: run, Key: key, Kind: contract.Workflow2Exec, Label: label, Phase: call.Phase, Lane: call.Lane, Item: contract.WorkflowItemID(call.Item), Detail: truncateBytes(detail, detailBytes)}); err != nil {
			return scriptReply{Error: err.Error(), Label: label}
		}
		end := contract.Workflow2NodeEndRequest{Run: run, Key: key, State: contract.Workflow2NodeDone}
		reply := func() scriptReply {
			// Builds must not fan out, whatever the script does around them.
			if builds := r.w.config.Builds; builds != nil {
				release, err := builds.acquire(ctx, nil)
				if err != nil {
					return scriptReply{Error: "stopped while it waited for the build lock", Label: label}
				}
				defer release()
			}
			timeout := stepTimeout
			if opts.Timeout > 0 {
				timeout = time.Duration(opts.Timeout) * time.Second
			}
			result, reason := runCommand(ctx, r.w.config.Workdir, argv, opts.commandOpts, timeout)
			data, _ := json.Marshal(result)
			end.Result = string(data)
			if reason != "" {
				return scriptReply{Error: reason, Label: label, RawText: result.Stderr}
			}
			return scriptReply{Value: result}
		}()
		r.mu.Lock()
		stopped := own.stopped
		r.mu.Unlock()
		switch {
		case stopped != "":
			reply = scriptReply{Error: "stopped by " + stopped, Label: label}
			end.State, end.Reason = contract.Workflow2NodeStopped, reply.Error
		case reply.Error != "":
			end.State, end.Reason = contract.Workflow2NodeFailed, reply.Error
		}
		if err := r.w.config.Engine.Workflow2NodeEnd(context.WithoutCancel(ctx), end); err != nil {
			log.Printf("workflow %s node %s end: %v", run, key[:12], err)
		}
		return reply
	})
}

// take is the script's next inbox items: when it starts, the items the run took and never ended, which a box restart or a new
// version left; then one waiting item, waiting for one while there are none.
func (r *workflowRun) take(vm context.Context, exe *execution2) ([]contract.Workflow2Item, error) {
	run := exe.workflow.Run
	exe.mu.Lock()
	retake := !exe.retaken
	exe.retaken = true
	exe.mu.Unlock()
	if retake {
		taken, err := r.w.config.Engine.Workflow2Take(vm, contract.Workflow2TakeRequest{Run: run, Max: 100, Retake: true})
		if err != nil {
			return nil, err
		}
		if len(taken.Items) > 0 {
			return taken.Items, nil
		}
	}
	for {
		taken, err := r.w.config.Engine.Workflow2Take(vm, contract.Workflow2TakeRequest{Run: run, Max: 1})
		if err != nil {
			return nil, err
		}
		if len(taken.Items) > 0 {
			return taken.Items, nil
		}
		select {
		case <-r.nudge:
		case <-time.After(inboxPoll):
		case <-vm.Done():
			return nil, errors.New("the script stopped")
		}
	}
}

func (r *workflowRun) postCall(vm context.Context, exe *execution2, call scriptCall) scriptReply {
	var body struct {
		Text  string          `json:"text"`
		Data  json.RawMessage `json:"data"`
		Paths []string        `json:"paths"`
	}
	if err := json.Unmarshal(call.Payload, &body); err != nil {
		return scriptReply{Error: "post: " + err.Error()}
	}
	req := contract.Workflow2PostRequest{Run: exe.workflow.Run, Text: body.Text, Data: contract.JSONData(body.Data), Key: exe.key("post", call.Payload, nil, "", call.Item)}
	for _, path := range body.Paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.w.config.Workdir, path)
		}
		attachment, err := r.w.config.Upload(vm, path)
		if err != nil {
			return scriptReply{Error: "post: " + err.Error()}
		}
		req.Attachments = append(req.Attachments, attachment)
	}
	if err := r.w.config.Engine.Workflow2Post(vm, req); err != nil {
		return scriptReply{Error: "post: " + err.Error()}
	}
	return scriptReply{Value: nil}
}

// clearTrees removes the run's worktrees once it ends. Their branches stay, in the repository.
func (r *workflowRun) clearTrees() {
	r.mu.Lock()
	trees := r.trees
	r.trees = nil
	r.mu.Unlock()
	if len(trees) == 0 {
		return
	}
	r.w.repo.Lock()
	defer r.w.repo.Unlock()
	for _, dir := range trees {
		dropWorktree(context.Background(), r.w.config.Workdir, dir)
	}
	_ = os.Remove(filepath.Join(r.w.config.Trees, string(r.workflow.Run)))
}

// Starts is how many runs the box has started, to pass to Reconcile with a list read after it.
func (w *Workflows) Starts() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.starts
}

// Reconcile stops the runs this box serves that live is missing: the engine ended them while the box was away, so no stop
// reached it. They end without reporting, since the engine has already ended them. Only runs among the first starts are
// checked, since a run started after the list was asked for may be missing from it.
func (w *Workflows) Reconcile(live []contract.Workflow2Run, starts uint64) {
	keep := make(map[contract.WorkflowRunID]bool)
	for _, run := range live {
		if run.State.Live() {
			keep[run.Run] = true
		}
	}
	w.mu.Lock()
	stop := make(map[contract.WorkflowRunID]*workflowRun)
	for id, run := range w.runs {
		if !keep[id] && run.seq <= starts {
			stop[id] = run
		}
	}
	w.mu.Unlock()
	for id, run := range stop {
		log.Printf("workflow %s: ended while the box was away; stopping it", id)
		run.cancel()
	}
}

// ReconcileOnReconnect is the engine channel's connect hook. The box says hello once, so after a reconnect (the second
// connect on) the list is how it learns of runs the engine ended meanwhile. It returns a channel closed when that check is
// done, or nil when connected is false, this is the first connect, or there are no workflows.
func ReconcileOnReconnect(ctx context.Context, connected bool, channels *atomic.Int32, w *Workflows, session contract.SessionID, list func(context.Context, contract.Workflow2ListRequest) (contract.Workflow2ListResponse, error)) <-chan struct{} {
	if !connected || channels.Add(1) <= 1 || w == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		starts := w.Starts()
		resp, err := list(ctx, contract.Workflow2ListRequest{Session: session})
		if err != nil {
			log.Printf("workflows after reconnecting: %v", err)
			return
		}
		w.Reconcile(resp.Runs, starts)
	}()
	return done
}

// Shell is what runs ahead of each command of the run's agents: its CLI socket and the build lock's shims.
func (w *Workflows) Shell(id contract.WorkflowRunID) string {
	if run := w.run(id); run != nil {
		run.mu.Lock()
		defer run.mu.Unlock()
		return run.shell
	}
	return ""
}

func orEmpty(opts json.RawMessage) json.RawMessage {
	if len(opts) == 0 || string(opts) == "null" {
		return json.RawMessage("{}")
	}
	return opts
}

// shellQuote quotes text for sh.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}
