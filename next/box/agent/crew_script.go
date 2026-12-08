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
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/codemode"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
)

// crewCall is one call from a script. Payload and Opts identify a step, with Parent, the enclosing workflow's key. Lane
// comes out of the script's options before they reach here, so tagging a step with its subject keeps its key.
type crewCall struct {
	Op      string          `json:"op"`
	Parent  string          `json:"parent"`
	Phase   string          `json:"phase"`
	Lane    string          `json:"lane"`
	Scope   string          `json:"scope"` // the box start for a body's steps, the queue row for a handler's; empty outside a service
	Event   int64           `json:"event"` // the queue row of a handler's calls
	Payload json.RawMessage `json:"payload"`
	Opts    json.RawMessage `json:"opts"`
	run     *execution      // the execution that made the call
}

type crewReply struct {
	Value   any    `json:"value,omitempty"`
	Error   string `json:"error,omitempty"`
	Step    string `json:"step,omitempty"`
	RawText string `json:"rawText,omitempty"`
	stored  bool   // the journal had it, so this box may never have run it
}

// script runs the newest version of the script and serves its calls until it ends. A reload stops that version's VM and runs
// the next one. Steps keep running across it, and stop with the script.
func (c *Crew) script(ctx context.Context) (string, error) {
	work, cancel := context.WithCancel(ctx)
	var steps sync.WaitGroup
	defer steps.Wait()
	defer cancel()
	for first := true; ; first = false {
		c.mu.Lock()
		workflow := c.workflow
		c.mu.Unlock()
		if !first {
			log.Printf("workflow %s: running version %d", workflow.Run, workflow.Version)
		}
		final, reloaded, err := c.execute(ctx, work, &steps, workflow)
		if !reloaded {
			return final, err
		}
	}
}

// execute runs one version in a VM of its own and serves its calls, until the script ends or a newer version arrives. A step
// this version started replies to its VM, so a stopped VM's replies go nowhere.
func (c *Crew) execute(ctx, work context.Context, steps *sync.WaitGroup, workflow contract.BoxWorkflow) (string, bool, error) {
	vm, stop := context.WithCancel(ctx)
	run := &execution{version: workflow.Version, seen: make(map[string]int), ctx: vm, steps: steps}
	var reloaded atomic.Bool
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-c.reloads:
				c.mu.Lock()
				newer := c.workflow.Version != workflow.Version
				c.mu.Unlock()
				if newer {
					reloaded.Store(true)
					stop()
					return
				}
			case <-vm.Done():
				return
			}
		}
	}()
	defer func() { stop(); <-watched }()
	args := workflow.Args
	if args == "" {
		args = "null"
	}
	var service *serviceMode
	if workflow.Subscription != "" {
		service = &serviceMode{Scope: "boot:" + c.boot}
	}
	end, err := c.runScript(work, run, workflow.Script, args, "", 0, service)
	if err == nil && end.Failure == nil && end.Served {
		// The body has set up. The run now hands events to handlers, until a reload or the end of the run stops the VM.
		c.serve(work, run, workflow)
	}
	switch {
	case reloaded.Load():
		return "", true, nil
	case ctx.Err() != nil:
		return "", false, ctx.Err()
	case err != nil:
		return "", false, err
	case end.Failure != nil:
		return "", false, errors.New(end.Failure.Report)
	}
	return end.Value, false, nil
}

// scriptEnd is how a script ended: with its result as JSON text, or with a failure.
type scriptEnd struct {
	Value   string         `json:"value"`
	Failure *scriptFailure `json:"failure"`
	Served  bool           `json:"served"` // the body ended after serve(): the run now handles events
}

// serviceMode is what a script of a subscription's run knows about its place. Scope keys the steps of the body: the box start.
// A handler's VM runs the same script again with Handler set, and its steps take the queue row as their scope, once serve()
// hands it the event. A child script keeps the scope and row of the call that started it.
type serviceMode struct {
	Scope   string        `json:"scope"`
	Row     int64         `json:"row"`
	Handler *handlerEvent `json:"handler,omitempty"`
}

type handlerEvent struct {
	Row   int64           `json:"row"`
	Key   string          `json:"key"`
	Event json.RawMessage `json:"event"`
}

// scriptFailure is why a script threw. A parent script reads the Reason, a failed run shows the Report, and Step names the
// step whose failure it was, if one did.
type scriptFailure struct {
	Reason  string `json:"reason"`
	Report  string `json:"report"`
	Step    string `json:"step"`
	RawText string `json:"rawText,omitempty"`
}

const (
	// crewScriptMemory bounds one script's VM. A script holds the results of its steps, which are at most a megabyte each.
	crewScriptMemory = 256 << 20
	// crewAPI is the names of the script API, which crew_prelude.js builds and the script's own scope declares.
	crewAPI = "state, args, phase, log, console, status, agent, run, merge, post, serve, parallel, pipeline, workflow, Date, Math"
)

//go:embed crew_prelude.js
var crewPrelude string

// metaDeclaration is the start of a script's `export const meta`, which the engine reads and the script only needs as a value.
var metaDeclaration = regexp.MustCompile(`^((?:\s|//[^\n]*\n|/\*[\s\S]*?\*/)*)export\s+const\s+meta\b`)

// runScript runs source in a VM of its own on PiG's codemode sandbox and serves the calls it makes, with args as the script's
// `args`. A child script, at depth 1, is one level down from the run's own, under the key of the step that started it.
// It returns an error only when the VM could not finish: the run stopped, or the sandbox failed.
func (c *Crew) runScript(work context.Context, run *execution, source, args, parent string, depth int, service *serviceMode) (scriptEnd, error) {
	// A script waits hours for its workers, so the VM has no deadline: every step has its own timeout, and the run's turn
	// ends it when it is stopped.
	sandbox, err := codemode.NewSandbox(codemode.SandboxOptions{TimeoutMs: math.Inf(1), MemoryLimitBytes: crewScriptMemory, Globals: []codemode.Tool{
		{Name: "dyna.call", Execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var call crewCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return nil, err
			}
			call.run = run
			replied := make(chan crewReply, 1)
			run.steps.Go(func() { replied <- c.handle(work, call) })
			select {
			case reply := <-replied:
				return json.Marshal(reply)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		// The prelude sends one line at a time, in order, and the run waits for the last.
		{Name: "dyna.send", Execute: func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var call crewCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return nil, err
			}
			call.run = run
			switch call.Op {
			case "log", "failed":
				info := stepInfo{kind: contract.WorkflowStepLog, detail: finalText(call.Payload)}
				c.step(work, call, info, func(context.Context, string) stepOutcome {
					if call.Op == "failed" {
						return stepOutcome{reason: info.detail}
					}
					return stepOutcome{}
				})
			case "status":
				// Not a step, so nothing replays it: a resumed script writes its lines again as it reaches them. The run goes on
				// without one that did not land.
				if err := c.config.Engine.WorkflowSetStatus(work, contract.WorkflowSetStatusRequest{Text: finalText(call.Payload)}); err != nil {
					log.Printf("workflow status: %v", err)
				}
			}
			return nil, nil
		}},
	}})
	if err != nil {
		return scriptEnd{}, err
	}
	defer sandbox.Close()
	argsLiteral, _ := json.Marshal(args)
	parentLiteral, _ := json.Marshal(parent)
	serviceLiteral, _ := json.Marshal(service)
	// The script is the body of a function that names the API, with its own block inside, so its declarations may reuse those
	// names. It starts on the first line, so the line numbers of its errors are its own.
	code := "async function script({" + crewAPI + "}) {{" + metaDeclaration.ReplaceAllString(source, "${1}const meta") + "\n}}\n" +
		"return await (" + crewPrelude + ")(dyna.call, dyna.send, " + string(argsLiteral) + ", " + string(parentLiteral) + ", " + strconv.Itoa(depth) + ", " + strconv.Quote(string(serviceLiteral)) + ")(script)"
	result, err := sandbox.Execute(run.ctx, code, codemode.ExecuteOptions{})
	if err != nil {
		return scriptEnd{}, err
	}
	if !result.OK {
		if result.Error.Kind != codemode.ErrorScript {
			return scriptEnd{}, errors.New(result.Error.Message)
		}
		// The script did not parse, so it never ran.
		return scriptEnd{Failure: &scriptFailure{Reason: result.Error.Message, Report: result.Error.Name + ": " + result.Error.Message}}, nil
	}
	var end scriptEnd
	return end, json.Unmarshal(result.Value, &end)
}

// finalText is a run's result as a reply reads: a string as it is, anything else as JSON, and no result as nothing.
func finalText(value json.RawMessage) string {
	var text string
	if json.Unmarshal(value, &text) == nil {
		return text
	}
	return string(value)
}

func (c *Crew) handle(ctx context.Context, call crewCall) crewReply {
	switch call.Op {
	case "state_get", "state_set":
		if c.config.Workflow.Subscription != "" && call.Event == 0 {
			return crewReply{Error: "state belongs to an event: use the state that serve() gives the handler"}
		}
		if c.config.Workflow.Subscription == "" {
			if call.Op == "state_set" && (len(call.Payload) > 65536 || !json.Valid(call.Payload)) {
				return crewReply{Error: "state is JSON of at most 64 KiB"}
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if call.Op == "state_set" {
				c.dryState = append(json.RawMessage(nil), call.Payload...)
			}
			value := append(json.RawMessage(nil), c.dryState...)
			if len(value) == 0 {
				value = json.RawMessage("null")
			}
			return crewReply{Value: value}
		}
		req := contract.WorkflowStateRequest{Row: call.Event}
		if call.Op == "state_set" {
			req.Value = call.Payload
		}
		response, err := c.config.Engine.WorkflowState(ctx, req)
		if err != nil {
			return crewReply{Error: err.Error()}
		}
		return crewReply{Value: response.Value}
	case "agent":
		return c.agentCall(ctx, call)
	case "run":
		return c.commandCall(ctx, call)
	case "merge":
		return c.mergeCall(ctx, call)
	case "post":
		return c.postCall(ctx, call)
	case "workflow":
		return c.workflowCall(ctx, call)
	}
	return crewReply{Error: "unknown script call " + call.Op}
}

// stepKey hashes what a step is, never when it ran, so parallel steps replay in any order and an edited one misses. Only a
// true duplicate of an earlier call in this execution gets an ordinal.
func (c *Crew) stepKey(call crewCall, profile contract.ProfileName) string {
	canonical := func(raw json.RawMessage) any {
		var value any
		_ = json.Unmarshal(raw, &value)
		return value
	}
	parts := []any{call.Op, canonical(call.Payload), canonical(call.Opts), call.Parent, profile}
	if call.Scope != "" {
		parts = append(parts, call.Scope)
	}
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	key := hex.EncodeToString(sum[:])
	ordinal := 0
	if run := call.run; run != nil {
		run.mu.Lock()
		ordinal = run.seen[key]
		run.seen[key]++
		run.mu.Unlock()
	}
	if ordinal > 0 {
		sum = sha256.Sum256(fmt.Appendf(nil, "%s#%d", key, ordinal))
		key = hex.EncodeToString(sum[:])
	}
	return key
}

type stepInfo struct {
	kind    contract.WorkflowStepKind
	feature contract.WorkflowFeature // the switch that gates this step, or none
	label   string
	phase   string
	profile contract.ProfileName
	detail  string
}

// name is how the run's end and a failed entry call the step: its label, or the start of its prompt or command.
func (s stepInfo) name() string {
	if s.label != "" {
		return s.label
	}
	line, _, _ := strings.Cut(strings.TrimSpace(s.detail), "\n")
	if runes := []rune(line); len(runes) > stepNameRunes {
		line = string(runes[:stepNameRunes])
	}
	return string(s.kind) + ": " + line
}

// stepOutcome is what a step did. A nonempty reason means it failed.
type stepOutcome struct {
	value      any
	reason     string
	rawText    string                // the last assistant text, kept in the journal only on failure
	cause      contract.FailureCause // set for the failures that have a type
	transcript string
	usage      contract.Usage
}

// step journals one call: a stored outcome returns at once, a step running in this box is joined, and anything else runs and
// stores its own. A step cut off by the end of the script or of the box stores nothing, so it runs again.
func (c *Crew) step(ctx context.Context, call crewCall, info stepInfo, work func(context.Context, string) stepOutcome) crewReply {
	if info.phase == "" {
		info.phase = call.Phase
	}
	key, name := c.stepKey(call, info.profile), info.name()
	// After a reload, the new version's call waits for the step the old one started, and its worker.
	c.mu.Lock()
	if joined, ok := c.running[key]; ok {
		c.mu.Unlock()
		select {
		case <-joined.done:
			return joined.reply
		case <-ctx.Done():
			return crewReply{Error: "the run stopped", Step: name}
		}
	}
	own := &runningStep{done: make(chan struct{})}
	c.running[key] = own
	c.mu.Unlock()
	own.reply = c.journal(ctx, call, key, name, info, work)
	c.mu.Lock()
	delete(c.running, key)
	c.mu.Unlock()
	close(own.done)
	return own.reply
}

// journal returns a step's stored outcome, or runs the step under the version that called it and stores what it did.
func (c *Crew) journal(ctx context.Context, call crewCall, key, name string, info stepInfo, work func(context.Context, string) stepOutcome) crewReply {
	detail := info.detail
	if len(detail) > stepDetailBytes {
		detail = strings.ToValidUTF8(detail[:stepDetailBytes], "")
	}
	lane := strings.TrimSpace(call.Lane)
	if runes := []rune(lane); len(runes) > laneRunes {
		lane = string(runes[:laneRunes])
	}
	stored, err := c.config.Engine.WorkflowStepStart(ctx, contract.WorkflowStepStartRequest{Key: key, Parent: call.Parent, Kind: info.kind, Name: name, Phase: info.phase, Lane: lane, Profile: info.profile, Detail: detail, Version: call.run.number(), Event: call.Event, Feature: info.feature})
	if err != nil {
		return crewReply{Error: err.Error(), Step: name}
	}
	switch stored.State {
	case contract.WorkflowStepDone:
		return crewReply{Value: json.RawMessage(cmp.Or(stored.Result, "null")), stored: true}
	case contract.WorkflowStepFailed:
		return crewReply{Error: stored.Reason, Step: name, RawText: stored.RawText}
	}
	out := work(ctx, key)
	if ctx.Err() != nil {
		return crewReply{Error: "the run stopped", Step: name}
	}
	end := contract.WorkflowStepEndRequest{Key: key, State: contract.WorkflowStepDone, Reason: out.reason, Transcript: out.transcript, Usage: out.usage}
	data, err := json.Marshal(out.value)
	switch {
	case err != nil:
		end.Reason = err.Error()
	case len(data) > stepResultBytes:
		end.Reason = fmt.Sprintf("the result is %d bytes, over the limit of %d", len(data), stepResultBytes)
	}
	if end.Reason != "" {
		end.State = contract.WorkflowStepFailed
		end.RawText = out.rawText
		if len(end.RawText) > stepResultBytes {
			end.RawText = strings.ToValidUTF8(end.RawText[:stepResultBytes], "")
		}
	} else {
		end.Result = string(data)
	}
	if err := c.config.Engine.WorkflowStepEnd(ctx, end); err != nil {
		return crewReply{Error: err.Error(), Step: name}
	}
	if end.Reason != "" {
		return crewReply{Error: end.Reason, Step: name, RawText: end.RawText}
	}
	return crewReply{Value: out.value}
}

type commandOpts struct {
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	Timeout int               `json:"timeout"` // seconds
	Check   *bool             `json:"check"`
	Label   string            `json:"label"`
	Phase   string            `json:"phase"`
}

type commandResult struct {
	Code       int    `json:"code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"durationMs"`
}

func (c *Crew) commandCall(ctx context.Context, call crewCall) crewReply {
	var opts commandOpts
	refused := strictOpts(call.Opts, &opts)
	var argv []string
	var script string
	if json.Unmarshal(call.Payload, &script) == nil {
		argv = []string{"sh", "-c", script}
	} else if err := json.Unmarshal(call.Payload, &argv); err != nil {
		argv = nil
	}
	detail := strings.Join(argv, " ")
	if script != "" {
		detail = script
	}
	info := stepInfo{kind: contract.WorkflowStepCommand, feature: contract.WorkflowFeatureRun, label: opts.Label, phase: opts.Phase, detail: detail}
	return c.step(ctx, call, info, func(ctx context.Context, key string) stepOutcome {
		if err := c.waitUnpaused(ctx, key); err != nil {
			return stepOutcome{reason: "the run stopped"}
		}
		if refused != nil {
			return stepOutcome{reason: "run options: " + refused.Error()}
		}
		if len(argv) == 0 {
			return stepOutcome{reason: "run takes a string or a list of strings"}
		}
		// Builds must not fan out, whatever the script does around them.
		release, err := c.builds.acquire(ctx, nil)
		if err != nil {
			return stepOutcome{reason: err.Error()}
		}
		defer release()
		return c.command(ctx, argv, opts)
	})
}

// timeout is how long a worker or command may run: what the script asked for in seconds, else the room's default for workflows,
// else stepTimeout when the engine sent none.
func (c *Crew) timeout(seconds int) time.Duration {
	c.mu.Lock()
	inherited := c.workflow.Timeout
	c.mu.Unlock()
	if seconds = cmp.Or(seconds, inherited); seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return stepTimeout
}

func (c *Crew) command(ctx context.Context, argv []string, opts commandOpts) stepOutcome {
	limit := c.timeout(opts.Timeout)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = c.config.Workdir
	if opts.Cwd != "" {
		cmd.Dir = filepath.Join(c.config.Workdir, opts.Cwd)
		if filepath.IsAbs(opts.Cwd) {
			cmd.Dir = opts.Cwd
		}
	}
	cmd.Env = append(os.Environ(), "DYNA_BUILD_LOCK=held") // The caller holds it, so a build in this command must not queue.
	for name, value := range opts.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr tail
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	started := time.Now()
	// Low priority, like a command of the shell tool: the box agent keeps its CPU while a build uses the cap.
	err := shell.StartLowPriority(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	result := commandResult{Code: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String(), DurationMS: time.Since(started).Milliseconds()}
	out := stepOutcome{value: result}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		out.reason = fmt.Sprintf("timed out after %s", limit)
		return out
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		out.reason = err.Error()
	} else if err != nil && (opts.Check == nil || *opts.Check) {
		out.reason = fmt.Sprintf("exit code %d: %s", result.Code, strings.TrimSpace(result.Stderr))
	}
	return out
}

func (c *Crew) postCall(ctx context.Context, call crewCall) crewReply {
	var body struct {
		To   json.RawMessage `json:"to"`
		Text string          `json:"text"`
		Data json.RawMessage `json:"data"`
	}
	refused := json.Unmarshal(call.Payload, &body)
	var mentions []string
	var one string
	if refused == nil {
		if json.Unmarshal(body.To, &one) == nil {
			mentions = []string{one}
		} else if json.Unmarshal(body.To, &mentions) != nil {
			refused = errors.New("it takes one mention or a list of them")
		}
	}
	text := body.Text
	return c.step(ctx, call, stepInfo{kind: contract.WorkflowStepPost, feature: contract.WorkflowFeaturePost, detail: text}, func(ctx context.Context, key string) stepOutcome {
		if refused != nil {
			return stepOutcome{reason: "post: " + refused.Error()}
		}
		sent, err := c.config.Engine.WorkflowPost(ctx, contract.PostRequest{Text: text, Data: contract.JSONData(body.Data), Mentions: mentions, ClientID: key})
		if err != nil {
			return stepOutcome{reason: err.Error()}
		}
		return stepOutcome{value: sent}
	})
}

// workflowCall runs a child script from the checkout, in a VM of its own, and returns its result. It always runs again, so an
// edited child takes effect, and its own steps find their results under this key.
func (c *Crew) workflowCall(ctx context.Context, call crewCall) crewReply {
	var body struct {
		Ref  string          `json:"ref"`
		Args json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(call.Payload, &body); err != nil {
		return crewReply{Error: "workflow: " + err.Error()}
	}
	path := body.Ref
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.config.Workdir, path)
	}
	info := stepInfo{kind: contract.WorkflowStepWorkflow, feature: contract.WorkflowFeatureWorkflow, detail: body.Ref}
	key, name := c.stepKey(call, ""), info.name()
	if _, err := c.config.Engine.WorkflowStepStart(ctx, contract.WorkflowStepStartRequest{Key: key, Parent: call.Parent, Kind: info.kind, Name: name, Phase: call.Phase, Detail: body.Ref, Version: call.run.number(), Event: call.Event, Feature: info.feature}); err != nil {
		return crewReply{Error: err.Error(), Step: name}
	}
	script, err := os.ReadFile(path)
	if err != nil {
		if end := c.config.Engine.WorkflowStepEnd(ctx, contract.WorkflowStepEndRequest{Key: key, State: contract.WorkflowStepFailed, Reason: err.Error()}); end != nil {
			err = end
		}
		return crewReply{Error: err.Error(), Step: name}
	}
	end, err := c.runScript(ctx, call.run, string(script), string(body.Args), key, 1, &serviceMode{Scope: call.Scope, Row: call.Event})
	if err != nil {
		// The VM stopped with the run, or with this version of it, so the step is left open for the next to join.
		return crewReply{Error: err.Error(), Step: name}
	}
	stop := contract.WorkflowStepEndRequest{Key: key, State: contract.WorkflowStepDone, Result: end.Value}
	if end.Failure != nil {
		stop.State, stop.Result, stop.Reason = contract.WorkflowStepFailed, "", end.Failure.Reason
	}
	if err := c.config.Engine.WorkflowStepEnd(ctx, stop); err != nil {
		return crewReply{Error: err.Error(), Step: name}
	}
	if end.Failure != nil {
		if end.Failure.Step == "" {
			end.Failure.Step = body.Ref
		}
		return crewReply{Error: end.Failure.Reason, Step: end.Failure.Step, RawText: end.Failure.RawText}
	}
	return crewReply{Value: json.RawMessage(end.Value)}
}

// tail keeps the last bytes of a stream.
type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if extra := len(t.data) - commandOutputBytes; extra > 0 {
		t.data = t.data[extra:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.data), "")
}

// waitUnpaused holds new calls and each worker before its next request.
func (c *Crew) waitUnpaused(ctx context.Context, key string) error {
	for {
		c.mu.Lock()
		paused, changed := (c.workflow.Paused && !slices.Contains(c.workflow.ReleasedSteps, key)) || slices.Contains(c.workflow.PausedSteps, key), c.pauseChanged
		c.mu.Unlock()
		if !paused {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
