package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/codemode"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/computer"
	"github.com/resident-labs/dyna/box/mcpcatalog"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

// Codemode: exec runs one shell command as bash would, or a script the agent wrote, in the sandbox workflow scripts run in.
// Every tool is a function in a script, and each call goes the way the agent's own call or dyna command would, with the same rights.

const (
	codemodeAPI    = "tools, dyna, mcp, ALL_TOOLS, text, image, notify, clock, store, load, console, exit"
	codemodeMemory = 256 << 20
	storeLimit     = 256 << 10 // characters of keys and JSON that store keeps
	longestSleep   = 12 * time.Hour
	// A sleeping agent holds its turn and its place in the run.
	longestAgentSleep = 10 * time.Minute
	// How long an ended script's open calls have to return: well within the time a stopped agent has to settle.
	openCallGrace = 2 * time.Second
	keptCalls     = 256  // calls a script's transcript row lists, as many as the reader shows
	answerDepth   = 2    // levels of objects that ALL_TOOLS shows of an answer
	wholeType     = -1   // a request's type, with every level
	longestAnswer = 1500 // characters of an MCP tool's output type
	keptArgument  = 200  // bytes of each text argument it keeps

	oldBox = "This box started before codemode, so it can't run exec. It needs a restart: ask the user or your parent to run `dyna session refresh` for you."
)

//go:embed codemode_prelude.js
var codemodePrelude string

const (
	execFunctions = "- `ALL_TOOLS` lists every function and its arguments. Filter it: it's long.\n" +
		"- Each function takes one object and returns one. A failed call throws, but a command's exit code doesn't.\n" +
		"- Calls in one message can run together, so read a file only after the call that makes it.\n"
	execQuoting = "- A backtick or `${` in shell text ends a template string, so use `command`."

	sessionExecDescription = "Runs a shell command or a script in your box. After 30 seconds, or when the user writes to you, it keeps running and you get the result when it ends.\n\n" +
		"`command` is shell text that bash runs exactly as written. Use it whenever that is enough. It shows the last 12 KB of output and names a file with the rest.\n\n" +
		"`code` is JavaScript. Everything Dyna can do is an async function in it, and only what you return or pass to `text()` or `image()` comes back.\n\n" +
		"```\ntools    bash  job  read  write  edit\ndyna     every dyna command, such as dyna.pr.open({...})\nmcp      your room's MCP tools, as mcp.SERVER.TOOL({...})\nclock    now  sleep (up to 12 hours)\n```\n\n" +
		execFunctions +
		"- `notify(text)` tells you something while the script runs. `store(key, value)` and `load(key)` keep small values for later.\n" +
		execQuoting
	agentExecDescription = "Runs a shell command or a script in your box and waits until it ends.\n\n" +
		"`command` is shell text that bash runs exactly as written. Use it whenever that is enough.\n\n" +
		"`code` is JavaScript. Everything you can do is an async function in it, and only what you return or pass to `text()` or `image()` comes back to you.\n\n" +
		"```\ntools    bash  read  write  edit  grep  find  ls\ndyna     post, and the dyna commands that only read, such as dyna.web({ query })\nmcp      the room's shared MCP tools, as mcp.SERVER.TOOL({...})\nclock    now  sleep\n```\n\n" +
		execFunctions +
		"- Nothing goes on in the background, and `clock.sleep(ms)` waits 10 minutes at most.\n" +
		execQuoting
)

// execTool is exec as a session or a workflow agent sees it. It runs in the box, like the workspace tools.
func execTool(workspace compute.Dispatcher, agent bool) compute.Tool {
	description, host := sessionExecDescription, `"host":{"type":"string","description":"With command: another machine to run it on"},`
	if agent {
		description, host = agentExecDescription, ""
	}
	return compute.Tool{ToolDefinition: extension.ToolDefinition{
		Name:          contract.ExecTool,
		Label:         contract.ExecTool,
		PromptSnippet: "Run a shell command, or JavaScript that calls any Dyna tool",
		Description:   description,
		Parameters:    json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","description":"One shell command, as plain text. Give this or code"},"code":{"type":"string","description":"A script. Top-level await works"},"title":{"type":"string","description":"What it is for, in a few words"},` + host + `"cwd":{"type":"string","description":"With command: the folder it starts in"},"timeout":{"type":"integer","description":"With command: seconds before it is stopped, at most 7200"}}}`),
	}, Run: func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		// Checked before it leaves, because an older box ignores what it doesn't know and would run the rest.
		args, err := parseExec(req.Args, agent)
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		result := workspace.Call(ctx, req)
		if strings.HasPrefix(result.Error, compute.UnknownTool) {
			result.Error = oldBox
		}
		// A box that started before exec took a command asks for code, so it gets the command as a script.
		if args.Command != "" && strings.HasPrefix(result.Error, "code is required") {
			bash := map[string]any{"command": args.Command}
			if args.Timeout != 0 {
				bash["timeout"] = args.Timeout
			}
			switch {
			case !agent:
				bash["description"], bash["host"], bash["cwd"] = args.Title, args.Host, args.Cwd
			case args.Cwd != "": // an agent's tools.bash takes no folder
				bash["command"] = "cd -- '" + strings.ReplaceAll(args.Cwd, "'", `'\''`) + "' || exit\n" + args.Command
			}
			call, err := json.Marshal(bash)
			if err != nil {
				return contract.ToolResult{Error: err.Error()}
			}
			// Its job shows the title, or else the script, so an untitled command gives its first line.
			line, _, _ := strings.Cut(strings.TrimSpace(args.Command), "\n")
			req.Args, err = json.Marshal(map[string]any{"title": cmp.Or(args.Title, line), "code": "const r = await tools.bash(" + string(call) + "); text(r.output.trimEnd()); text(`[${r.status}]`)"})
			if err != nil {
				return contract.ToolResult{Error: err.Error()}
			}
			// A box answers a call ID it has seen with the first result. Root stays the model's call.
			req.Call = "exec_" + rand.Text()
			return workspace.Call(ctx, req)
		}
		return result
	}}
}

// scriptFunction is one function of a script: an ALL_TOOLS entry and what runs it.
type scriptFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Arguments   string `json:"arguments"`
	Returns     string `json:"returns"`

	method contract.Method // what a dyna function calls in the engine
	run    func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error)
}

// codemodeTool runs exec calls in the box.
type codemodeTool struct {
	files  func(contract.ToolScope) compute.Dispatcher // the file tools, in the caller's scope
	jobs   *shell.Server
	socket func(turn contract.TurnID, call, root string) (*compute.SessionCallSocket, error)
	// A workflow agent's own socket, and what runs ahead of each of its commands, until ctx ends.
	agentSocket func(ctx context.Context, agent contract.AgentID) (string, error)
	agentShell  func(ctx context.Context, agent contract.AgentID) (string, error)
	computer    computer.Agent
	storePath   string

	storeMu sync.Mutex
}

// scriptCallRecord is one call in the format the transcript reader shows.
type scriptCallRecord struct {
	Name       string                        `json:"name"`
	Args       string                        `json:"args,omitempty"`
	Status     contract.TranscriptCallStatus `json:"status"`
	Error      string                        `json:"error,omitempty"`
	DurationMs int64                         `json:"durationMs"`
}

// scriptRun is one script.
type scriptRun struct {
	tool   *codemodeTool
	scope  contract.ToolScope
	files  compute.Dispatcher
	req    contract.ToolRequest
	socket string
	shell  string  // runs ahead of each of a workflow agent's commands
	engine *Client // the script's own socket, bound to its call
	out    io.Writer
	open   sync.WaitGroup // calls that have not returned

	mu     sync.Mutex
	asleep int // clock.sleep calls running
	busy   int // other calls running
	next   int
	calls  []*scriptCallRecord
	images []contract.ToolContent
}

func (t *codemodeTool) Call(ctx context.Context, scope contract.ToolScope, req contract.ToolRequest) contract.ToolResult {
	args, err := parseExec(req.Args, scope.Tools != nil)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	r := &scriptRun{tool: t, scope: scope, files: t.files(scope), req: req}
	if args.Command != "" {
		return r.command(ctx, args)
	}
	if r.forAgent() {
		return r.runToEnd(ctx, args.Code, args.Title)
	}
	socket, err := t.socket(req.Turn, req.Call, req.Root)
	if err != nil {
		return contract.ToolResult{Error: "the call socket did not start, so the script did not run: " + err.Error()}
	}
	r.socket, r.engine = socket.Socket, NewClient(socket.Socket)
	answer, err := t.jobs.Run(ctx, shell.Run{Command: args.Code, Description: args.Title, CallID: req.Root, OnExit: func() {
		r.engine.http.CloseIdleConnections()
		socket.Close()
	}, Script: func(ctx context.Context, out io.Writer) int {
		r.out = out
		return r.execute(ctx, args.Code)
	}})
	completed := socket.Seal()
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	text, _, err := shell.FormatResult(answer, true)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	result := r.result(text, answer)
	result.TaskCompleted = completed
	return result
}

// execArgs is an exec call: a command or a script, and what belongs to a command.
type execArgs struct {
	Command, Code, Title, Host, Cwd string
	Timeout                         int

	Cmd         string          // models also write this for command
	Description string          // and this for title, as bash has it
	ToolSummary json.RawMessage // Antigravity adds it to every call
}

func parseExec(raw json.RawMessage, agent bool) (execArgs, error) {
	var args execArgs
	if err := strictOpts(raw, &args); err != nil {
		return args, fmt.Errorf("%s. exec takes command or code, and title; with command also host, cwd and timeout", argumentProblem(err))
	}
	if args.Cmd != "" && args.Command != "" {
		return args, errors.New("give command or cmd, not both: they are the same field")
	}
	args.Command, args.Title = cmp.Or(args.Command, args.Cmd), cmp.Or(args.Title, args.Description)
	command, code := strings.TrimSpace(args.Command) != "", strings.TrimSpace(args.Code) != ""
	switch {
	case command && code:
		return args, errors.New("give command or code, not both: command runs shell text, code runs JavaScript")
	case !command && !code:
		return args, errors.New("give command, which runs shell text, or code, which runs JavaScript")
	case code && (args.Host != "" || args.Cwd != "" || args.Timeout != 0):
		return args, errors.New("host, cwd and timeout belong to command. In code, pass them to tools.bash")
	case agent && args.Host != "":
		return args, errors.New("a workflow agent's command runs in its own box, so it takes no host")
	}
	if !command {
		args.Command = "" // a blank one beside code is none
	}
	return args, nil
}

// command runs exec's shell command: a session's as its bash call, and a workflow agent's to its end, as its tools.bash does.
func (r *scriptRun) command(ctx context.Context, args execArgs) contract.ToolResult {
	run := shell.Run{Command: args.Command, Description: args.Title, Host: contract.HostName(args.Host), Cwd: args.Cwd, Timeout: args.Timeout}
	if !r.forAgent() {
		bash, err := json.Marshal(run)
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		r.req.Tool, r.req.Args = "bash", bash
		return r.files.Call(ctx, r.req)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	prefix, err := r.tool.agentShell(ctx, r.scope.Agent)
	if err != nil {
		return contract.ToolResult{Error: "the agent's CLI socket did not start, so the command did not run: " + err.Error()}
	}
	run.Command, run.Cwd, run.CallID, run.Kill = prefix+"\n"+run.Command, r.path(run.Cwd), r.req.Root, true
	answer, err := r.tool.jobs.RunToEnd(ctx, run)
	if ctx.Err() != nil {
		return contract.ToolResult{Error: "The turn was stopped, and this command with it."}
	}
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	text, err := endedText(answer)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	return contract.ToolResult{Content: textContent(text)}
}

// endedText is what a workflow agent reads of a command or script that ended inside its call.
func endedText(answer shell.Result) (string, error) {
	text, _, err := shell.FormatText(strings.TrimLeft(strings.TrimRight(answer.Output, " \t\r\n")+"\n["+answer.Status+"]", "\n"), answer)
	return text, err
}

// forAgent says the script is a workflow agent's, which has a grant.
func (r *scriptRun) forAgent() bool { return r.scope.Tools != nil }

// runToEnd runs a workflow agent's script inside its call, as the agent's bash runs a command: nothing wakes the agent
// later. Ending ctx, as a stopped turn does, kills the script and the commands it waits for before the call returns. A call that
// ignores its end, such as a read of a pipe nobody writes to, is left behind.
func (r *scriptRun) runToEnd(ctx context.Context, code, title string) contract.ToolResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	socket, err := r.tool.agentSocket(ctx, r.scope.Agent)
	if err == nil {
		r.shell, err = r.tool.agentShell(ctx, r.scope.Agent)
	}
	if err != nil {
		return contract.ToolResult{Error: "the agent's CLI socket did not start, so the script did not run: " + err.Error()}
	}
	r.engine = NewClient(socket)
	defer r.engine.http.CloseIdleConnections()
	answer, err := r.tool.jobs.RunToEnd(ctx, shell.Run{Command: code, Description: title, CallID: r.req.Root, Kill: true, Script: func(ctx context.Context, out io.Writer) int {
		r.out = out
		return r.execute(ctx, code)
	}})
	returned := make(chan struct{})
	go func() {
		r.open.Wait()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(openCallGrace):
	}
	if ctx.Err() != nil {
		return contract.ToolResult{Error: "The turn was stopped, and this script with it."}
	}
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	text, err := endedText(answer)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	return r.result(text, answer)
}

// result is the script's answer: its text and images, and its calls for the transcript.
func (r *scriptRun) result(text string, answer shell.Result) contract.ToolResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	fields := map[string]any{"calls": r.calls}
	if answer.WakeSkipped {
		fields["wake_skipped"] = true // the engine wakes the session if it drops this answer
	}
	details, err := json.Marshal(fields)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	// The script only exits nonzero on failure. Individual shell exit codes are data for it.
	return contract.ToolResult{Content: append([]contract.ToolContent{{Type: "text", Text: text}}, r.images...), Details: details, IsError: answer.ExitCode != nil && *answer.ExitCode != 0}
}

// execute runs the script and returns its exit code. What goes wrong ends its output.
func (r *scriptRun) execute(ctx context.Context, code string) int {
	dyna := dynaFunctions()
	var saved map[string]json.RawMessage
	var err error
	if r.forAgent() {
		dyna, saved = agentDynaFunctions(), map[string]json.RawMessage{}
	} else if saved, err = r.tool.readStore(); err != nil {
		return r.fail("reading what earlier scripts stored: " + err.Error())
	}
	functions := slices.Concat(workspaceFunctions(r.files, r.scope), dyna, r.mcpFunctions(ctx))
	names, err := json.Marshal(functions)
	if err != nil {
		return r.fail(err.Error())
	}
	stored, err := json.Marshal(saved)
	if err != nil {
		return r.fail(err.Error())
	}
	// A call goes on until ctx ends it, and the sandbox returns only once every call has, so one that is slow to stop is left
	// behind. An agent's call gives those a moment too.
	detached := func(ctx context.Context, call func() (any, error)) (json.RawMessage, error) {
		type outcome struct {
			value json.RawMessage
			err   error
		}
		done := make(chan outcome, 1)
		r.open.Go(func() {
			value, err := call()
			if err != nil {
				done <- outcome{err: err}
				return
			}
			data, err := json.Marshal(value)
			done <- outcome{data, err}
		})
		select {
		case o := <-done:
			return o.value, o.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	globals := []codemode.Tool{
		{Name: "host.call", Execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var call struct {
				Name string
				Args json.RawMessage
			}
			if err := json.Unmarshal(raw, &call); err != nil {
				return nil, err
			}
			return detached(ctx, func() (any, error) { return r.call(ctx, functions, call.Name, call.Args) })
		}},
		{Name: "host.emit", Execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			return detached(ctx, func() (any, error) { return nil, r.emit(ctx, raw) })
		}},
	}
	value, failure, err := runScriptVM(ctx, code, codemodeAPI, codemodePrelude, []string{"host.call", "host.emit", string(names), string(stored), fmt.Sprint(storeLimit), fmt.Sprint(!r.forAgent())}, codemodeMemory, globals)
	switch {
	case ctx.Err() != nil:
		return r.fail("The script was stopped.")
	case err != nil:
		return r.fail(err.Error())
	case failure != nil:
		// Only a template string that starts before the error can have caused it.
		if at := strings.IndexByte(code, '`'); at >= 0 && strings.Count(code[:at], "\n") < failure.Line {
			failure.Report += "\nA backtick or ${…} in the text may have ended a template string. To run shell text as it is, give exec `command` instead of `code`."
		}
		return r.fail(failure.Report)
	}
	var thrown *string
	if err := json.Unmarshal(value, &thrown); err != nil {
		return r.fail(err.Error())
	}
	if thrown != nil {
		return r.fail(*thrown)
	}
	return 0
}

func (r *scriptRun) fail(reason string) int {
	_, _ = fmt.Fprintln(r.out, reason)
	return 1
}

// call runs one function for the script and records it for the transcript.
func (r *scriptRun) call(ctx context.Context, functions []scriptFunction, name string, args json.RawMessage) (any, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	running := &r.busy
	if name == "clock.sleep" {
		running = &r.asleep
	}
	r.count(running, 1)
	defer r.count(running, -1)
	if name == "clock.sleep" {
		if r.forAgent() {
			return nil, sleep(ctx, args, longestAgentSleep, "10 minutes at most, because your turn waits with it")
		}
		return nil, sleep(ctx, args, longestSleep, "12 hours at most. Use a subscription for longer: dyna.subscription.add")
	}
	i := slices.IndexFunc(functions, func(f scriptFunction) bool { return f.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("%s does not exist", name)
	}
	var fields map[string]any
	if json.Unmarshal(args, &fields) != nil {
		return nil, fmt.Errorf("%s takes one object: %s", name, functions[i].Arguments)
	}
	if otherNames[name] != nil {
		err := realNames(name, fields)
		if err == nil {
			args, err = json.Marshal(fields)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	record := &scriptCallRecord{Name: strings.TrimPrefix(name, "tools."), Args: shortArguments(fields), Status: contract.TranscriptCallRunning}
	r.mu.Lock()
	r.next++
	if len(r.calls) < keptCalls {
		r.calls = append(r.calls, record)
	}
	r.mu.Unlock()
	started := time.Now()
	value, err := functions[i].run(ctx, r, args)
	r.mu.Lock()
	defer r.mu.Unlock()
	record.DurationMs, record.Status = time.Since(started).Milliseconds(), contract.TranscriptCallOK
	if err != nil {
		err = fmt.Errorf("%s: %w", name, err)
		record.Status, record.Error = contract.TranscriptCallError, err.Error()
		if ctx.Err() != nil {
			record.Status = contract.TranscriptCallCancelled
		}
	}
	return value, err
}

// otherNames are names models often write for a function's real fields, which alone are documented.
var otherNames = map[string]map[string]string{
	"tools.bash": {"cmd": "command"},
	"tools.job":  {"id": "job"},
	"dyna.post":  {"mention": "mentions", "message": "text"},
}

// realNames puts a call's fields under their real names.
func realNames(function string, fields map[string]any) error {
	for other, name := range otherNames[function] {
		value, ok := fields[other]
		if !ok {
			continue
		}
		if _, both := fields[name]; both {
			return fmt.Errorf("give %s or %s, not both: they are the same field", name, other)
		}
		if one, ok := value.(string); ok && name == "mentions" {
			value = []string{one}
		}
		fields[name] = value
		delete(fields, other)
	}
	if function != "tools.job" {
		return nil
	}
	switch fields["action"] {
	case "kill":
		fields["action"] = "stop"
	case "status", "read":
		fields["action"] = "output"
		if fields["job"] == nil {
			fields["action"] = "list"
		}
	case "start", "run":
		return errors.New("this doesn't start jobs. Give the command to exec as `command` instead of `code`: after 30 seconds it becomes a job by itself")
	}
	return nil
}

// count notes a call that starts or ends.
func (r *scriptRun) count(running *int, change int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*running += change
	shell.Sleeping(r.out, r.asleep > 0 && r.busy == 0)
}

// shortArguments are a call's arguments with long texts cut, for the row that names what the call was for.
func shortArguments(fields map[string]any) string {
	short := map[string]any{}
	for name, value := range fields {
		if text, ok := value.(string); ok {
			short[name] = strings.ToValidUTF8(text[:min(len(text), keptArgument)], "")
		}
	}
	data, _ := json.Marshal(short)
	return string(data)
}

func sleep(ctx context.Context, raw json.RawMessage, longest time.Duration, limit string) error {
	var args struct{ MS *float64 }
	if err := json.Unmarshal(raw, &args); err != nil || args.MS == nil || *args.MS < 0 {
		return errors.New("clock.sleep(ms) takes a number of milliseconds")
	}
	if *args.MS > float64(longest.Milliseconds()) {
		return errors.New("clock.sleep waits " + limit)
	}
	timer := time.NewTimer(time.Duration(*args.MS * float64(time.Millisecond)))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// emit takes what the script gives the agent or keeps for later.
func (r *scriptRun) emit(ctx context.Context, raw json.RawMessage) error {
	var item struct {
		Kind, Text, Key string
		Image, Value    json.RawMessage
		Remove          bool
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	switch item.Kind {
	case "text":
		_, err := fmt.Fprintln(r.out, item.Text)
		return err
	case "notify":
		r.tool.jobs.Notify(r.out, item.Text)
	case "store":
		return r.tool.writeStore(item.Key, item.Value, item.Remove)
	case "image":
		if err := r.image(ctx, item.Image); err != nil {
			_, _ = fmt.Fprintf(r.out, "[image not shown: %v]\n", err)
		}
	}
	return nil
}

// image shows the agent a picture, given as a path, a data URI or what read and screenshot return. It goes through read,
// which fits it to the model. Once the call has its answer, only the path can still reach the agent.
func (r *scriptRun) image(ctx context.Context, raw json.RawMessage) error {
	var path string
	if json.Unmarshal(raw, &path) != nil {
		var block struct{ Data string }
		if err := json.Unmarshal(raw, &block); err != nil || block.Data == "" {
			return errors.New("image() takes a path, or an image that a function returned")
		}
		path = "data:;base64," + block.Data
	}
	if _, encoded, ok := strings.Cut(path, ";base64,"); ok && strings.HasPrefix(path, "data:") {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return err
		}
		file, err := os.CreateTemp("", "dyna-image-*")
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		path = file.Name()
	}
	if shell.Backgrounded(r.out) {
		_, err := fmt.Fprintf(r.out, "[image: %s, open it with read]\n", path)
		return err
	}
	args, _ := json.Marshal(map[string]string{"path": path})
	result := r.files.Call(ctx, r.request("read", args))
	if result.Error != "" {
		return errors.New(result.Error)
	}
	i := slices.IndexFunc(result.Content, func(c contract.ToolContent) bool { return c.Type == "image" })
	if i < 0 {
		return fmt.Errorf("%s is not a picture read can show", path)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.images = append(r.images, result.Content[i])
	return nil
}

// request is a workspace call made under the script's own.
func (r *scriptRun) request(tool string, args json.RawMessage) contract.ToolRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	req := r.req
	req.Call, req.Tool, req.Args = fmt.Sprintf("%s/%d", r.req.Call, r.next), tool, args
	return req
}

func (t *codemodeTool) readStore() (map[string]json.RawMessage, error) {
	saved := map[string]json.RawMessage{}
	data, err := os.ReadFile(t.storePath)
	if errors.Is(err, os.ErrNotExist) {
		return saved, nil
	}
	if err != nil {
		return nil, err
	}
	return saved, json.Unmarshal(data, &saved)
}

// writeStore changes one key, so scripts that run at once keep each other's.
func (t *codemodeTool) writeStore(key string, value json.RawMessage, remove bool) error {
	t.storeMu.Lock()
	defer t.storeMu.Unlock()
	saved, err := t.readStore()
	if err != nil {
		return err
	}
	saved[key] = value
	if remove {
		delete(saved, key)
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	// Not every box has a state folder.
	if err := os.MkdirAll(filepath.Dir(t.storePath), 0755); err != nil {
		return err
	}
	temp := t.storePath + ".new"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return os.Rename(temp, t.storePath)
}

// What the functions that the box answers itself return.
type (
	bashAnswer struct {
		Output   string `json:"output"`
		ExitCode *int   `json:"exit_code"`
		Status   string `json:"status"`
	}
	desktopAnswer struct {
		Text  string                `json:"text"`
		Image *contract.ToolContent `json:"image,omitempty"`
	}
	previewAnswer struct {
		ContentHeight int                  `json:"contentHeight"`
		Console       []string             `json:"console"`
		Image         contract.ToolContent `json:"image"`
	}
)

var workspaceReturns = map[string]string{
	"read":  "string // the file's text, or for an image " + typeName(reflect.TypeFor[contract.ToolContent](), answerDepth),
	"write": "string",
	"edit":  "string",
	"grep":  "string",
	"find":  "string",
	"ls":    "string",
	"bash":  typeName(reflect.TypeFor[bashAnswer](), answerDepth),
	"job":   typeName(reflect.TypeFor[shell.Result](), answerDepth) + " | " + typeName(reflect.TypeFor[shell.Jobs](), answerDepth) + " for list",
}

// workspaceFunctions are the workspace tools the scope grants. Bash waits for its command to end.
func workspaceFunctions(files compute.Dispatcher, scope contract.ToolScope) []scriptFunction {
	var functions []scriptFunction
	for _, tool := range compute.Tools(files, scope.Worker, scope.Tools) {
		arguments := schemaArguments(tool.Parameters)
		var schema struct{ Properties map[string]json.RawMessage }
		_ = json.Unmarshal(tool.Parameters, &schema) // our own tools' schemas
		description := tool.Description
		if tool.Name == "bash" {
			where := "in your box, or on another machine with host,"
			if scope.Tools != nil {
				where = "in your box"
			}
			description = "Runs a command with bash " + where + " and waits until it ends. A failed command doesn't throw, so check exit_code."
		}
		functions = append(functions, scriptFunction{Name: "tools." + tool.Name, Description: description, Arguments: arguments, Returns: workspaceReturns[tool.Name], run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
			args, err := sandboxmcp.Arguments(tool, args)
			if err != nil {
				return nil, err
			}
			// The tools ignore what they don't know, so a command meant for another host or folder would run here.
			var given map[string]json.RawMessage
			if err := json.Unmarshal(args, &given); err != nil {
				return nil, err
			}
			for _, name := range slices.Sorted(maps.Keys(given)) {
				if schema.Properties[name] == nil {
					return nil, fmt.Errorf("unknown field %q. It takes %s", name, arguments)
				}
			}
			switch tool.Name {
			case "bash":
				run := shell.Run{CallID: r.req.Root, Env: []string{"DYNA_SOCKET=" + r.socket}}
				if r.forAgent() {
					// An agent's bash takes these two and nothing else, such as a host.
					var call struct {
						Command string
						Timeout float64
					}
					if err := json.Unmarshal(args, &call); err != nil {
						return nil, err
					}
					run = shell.Run{Command: r.shell + "\n" + call.Command, Timeout: int(math.Ceil(call.Timeout)), CallID: r.req.Root, Kill: true}
				} else if err := json.Unmarshal(args, &run); err != nil {
					return nil, err
				}
				if run.Host == "" {
					run.Cwd = r.path(run.Cwd)
				}
				result, err := r.tool.jobs.RunToEnd(ctx, run)
				if err != nil {
					return nil, err
				}
				return bashAnswer{result.Output, result.ExitCode, result.Status}, nil
			case "job":
				var call shell.JobCall
				if err := json.Unmarshal(args, &call); err != nil {
					return nil, err
				}
				return r.tool.jobs.ScriptJob(ctx, r.out, call)
			}
			result := files.Call(ctx, r.request(tool.Name, args))
			var text []string
			for _, block := range result.Content {
				text = append(text, block.Text)
			}
			switch {
			case result.Error != "":
				return nil, errors.New(result.Error)
			case result.IsError:
				return nil, errors.New(strings.Join(text, "\n"))
			case result.Structured != nil:
				return result.Structured, nil
			}
			return strings.Join(text, "\n"), nil
		}})
	}
	return functions
}

func (r *scriptRun) path(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(r.scope.Dir, path)
}

// engineMethod sends a call on the script's socket, which adds what the engine needs to know about its turn.
func (r *scriptRun) engineMethod(ctx context.Context, method contract.Method, body any) (json.RawMessage, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	answer, err := r.engine.post(ctx, method, data)
	var refused apiError
	if errors.As(err, &refused) && refused.message != "" {
		return nil, errors.New(refused.message)
	}
	if err != nil && !errors.As(err, &refused) {
		return nil, errors.New(callProblem(err).Message)
	}
	return answer, err
}

// functionName is an action's name in a script: the words of its command, or its area and name when several commands share it.
func functionName(tool, name string, cli []string) string {
	words := tool + " " + name
	if len(cli) == 1 {
		words = cli[0]
	}
	return "dyna." + strings.ReplaceAll(strings.ReplaceAll(words, "-", "_"), " ", ".")
}

// dynaFunctions are the actions of the method table an agent sees, and the ones the box runs itself.
var dynaFunctions = sync.OnceValue(func() []scriptFunction {
	var functions []scriptFunction
	add := func(method contract.Method, tool, name string, cli []string, help string, request reflect.Type, returns string, run func(ctx context.Context, r *scriptRun, input any) (any, error)) {
		arguments := typeArguments(request)
		functions = append(functions, scriptFunction{Name: functionName(tool, name, cli), Description: help, Arguments: arguments, Returns: returns, method: method, run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
			input := reflect.New(request)
			if err := strictOpts(args, input.Interface()); err != nil {
				return nil, fmt.Errorf("%s. It takes %s", argumentProblem(err), arguments)
			}
			return run(ctx, r, input.Interface())
		}})
	}
	for _, row := range tools.Methods() {
		if !row.AgentVisible() {
			continue
		}
		for _, a := range row.Actions {
			add(row.Method, a.Tool, a.Name, a.CLI, a.Help, a.Request, typeName(contract.ResponseTypes[row.Method], answerDepth), func(ctx context.Context, r *scriptRun, input any) (any, error) {
				var body any = input
				var err error
				if a.Op != "" {
					body = map[string]any{"operation": map[string]any{"kind": a.Op, "args": input}}
				}
				// Some actions name files, which the box reads.
				switch in := input.(type) {
				case *tools.PostInput:
					body, err = r.preparePost(ctx, *in)
				case *tools.ImageSaveInput:
					var archive []byte
					archive, err = skills.PackFolder(in.Path, r.scope.Dir)
					body = contract.ImageSaveRequest{Name: in.Name, Archive: archive, Room: in.Room}
				case *tools.SkillSaveInput:
					var save contract.SkillSaveRequest
					save, err = skills.Request(in.Path, r.scope.Dir, in.Room, in.Global)
					save.RootOnly, save.Hosts = in.RootOnly, in.Hosts
					body = save
				}
				if err != nil {
					return nil, err
				}
				return r.engineMethod(ctx, row.Method, body)
			})
		}
	}
	for _, a := range tools.BoxActions() {
		returns := reflect.TypeFor[desktopAnswer]()
		if a.Tool == "visual" {
			returns = reflect.TypeFor[previewAnswer]()
		}
		add("", a.Tool, a.Name, a.CLI, a.Help, a.Request, typeName(returns, answerDepth), func(ctx context.Context, r *scriptRun, input any) (any, error) {
			if preview, ok := input.(*tools.PreviewRequest); ok {
				doc, err := visual.ReadHTML(r.path(preview.File))
				if err != nil {
					return nil, err
				}
				if preview.Width == 0 {
					preview.Width = 800
				}
				if preview.Theme == "" {
					preview.Theme = "dark"
				}
				result, err := visual.Preview(ctx, doc, preview.Width, preview.Theme)
				if err != nil {
					return nil, err
				}
				return previewAnswer{result.ContentHeight, result.Console, pngBlock(result.PNG)}, nil
			}
			data, err := json.Marshal(input)
			if err != nil {
				return nil, err
			}
			// The desktop's own request has the fields of every action.
			var request computer.Request
			if err := json.Unmarshal(data, &request); err != nil {
				return nil, err
			}
			result, err := computer.Do(ctx, r.tool.computer, computer.Action(a.Name), request)
			if err != nil {
				return nil, err
			}
			answer := desktopAnswer{Text: result.Text}
			if result.PNG != nil {
				answer.Image = new(pngBlock(result.PNG))
			}
			return answer, nil
		})
	}
	return functions
})

// preparePost reads the files a post names.
func (r *scriptRun) preparePost(ctx context.Context, in tools.PostInput) (contract.PostRequest, error) {
	for i := range in.Paths {
		in.Paths[i] = r.path(in.Paths[i])
	}
	if in.HTML != "" {
		in.HTML = r.path(in.HTML)
	}
	return post.Prepare(ctx, in, func(ctx context.Context, path string) (contract.Attachment, error) {
		return post.UploadHTTP(ctx, r.engine.http, in.Room, path)
	})
}

// agentPostInput is a workflow agent's post, which only its parent gets.
type agentPostInput struct {
	Text  string   `json:"text,omitempty"`
	Paths []string `json:"paths,omitempty" desc:"Individual files to attach."`
}

// agentDynaFunctions are the dyna functions a workflow agent's socket lets through.
var agentDynaFunctions = sync.OnceValue(func() []scriptFunction {
	arguments := typeArguments(reflect.TypeFor[agentPostInput]())
	functions := []scriptFunction{{Name: "dyna.post", Description: "Post text and files to your parent, which wakes it.", Arguments: arguments, Returns: "{}", run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
		var in agentPostInput
		if err := strictOpts(args, &in); err != nil {
			return nil, fmt.Errorf("%s. It takes %s", argumentProblem(err), arguments)
		}
		body, err := r.preparePost(ctx, tools.PostInput{Text: in.Text, Paths: in.Paths})
		if err != nil {
			return nil, err
		}
		_, err = r.engineMethod(ctx, contract.MethodPost, body)
		return struct{}{}, err
	}}}
	for _, f := range dynaFunctions() {
		if agentReads(f.method) {
			functions = append(functions, f)
		}
	}
	return functions
})

func pngBlock(png []byte) contract.ToolContent {
	return contract.ToolContent{Type: "image", Data: base64.StdEncoding.EncodeToString(png), MimeType: "image/png"}
}

// argumentProblem names the argument a call got wrong.
func argumentProblem(err error) string {
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) {
		return fmt.Sprintf("%s must be %s, not %s", wrong.Field, typeName(wrong.Type, wholeType), wrong.Value)
	}
	return strings.TrimPrefix(err.Error(), "json: ")
}

// mcpFunctions are the room's MCP tools this agent may call. A box without MCP servers has none.
func (r *scriptRun) mcpFunctions(ctx context.Context) []scriptFunction {
	raw, err := r.engineMethod(ctx, mcpMethod(contract.MCPCatalogPath), contract.MCPCatalogRequest{})
	if err != nil {
		return nil
	}
	var answer contract.MCPCatalogResponse
	var servers []mcpcatalog.Server
	if json.Unmarshal(raw, &answer) != nil || json.Unmarshal(answer.Servers, &servers) != nil {
		return nil
	}
	var functions []scriptFunction
	for _, server := range servers {
		for _, tool := range server.Tools {
			functions = append(functions, scriptFunction{
				Name:        "mcp." + codemode.ToCodemodeIdentifier(server.Name) + "." + codemode.ToCodemodeIdentifier(tool.Name),
				Description: tool.Description, Arguments: schemaArguments(tool.InputSchema), Returns: schemaAnswer(tool.OutputSchema),
				run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
					raw, err := r.engineMethod(ctx, mcpMethod(contract.MCPInvokePath), contract.MCPInvokeRequest{Server: server.Name, Tool: tool.Name, Binding: server.Binding, Arguments: args})
					if err != nil {
						return nil, err
					}
					return mcpAnswer(raw)
				}})
		}
	}
	return functions
}

func mcpMethod(path string) contract.Method { return contract.Method(strings.TrimPrefix(path, "/v1/")) }

// mcpAnswer is an MCP result as a script reads it: its structured content, or its text, parsed when that is JSON. One with
// anything else, such as an image, stays a list of blocks.
func mcpAnswer(raw json.RawMessage) (any, error) {
	var answer contract.MCPInvokeResponse
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, err
	}
	var result struct {
		Content           []contract.ToolContent `json:"content"`
		StructuredContent json.RawMessage        `json:"structuredContent"`
		IsError           bool                   `json:"isError"`
	}
	if err := json.Unmarshal(answer.Result, &result); err != nil {
		return nil, err
	}
	var text []string
	for _, block := range result.Content {
		if block.Type == "text" {
			text = append(text, block.Text)
		}
	}
	joined := strings.Join(text, "\n")
	switch {
	case answer.IsError || result.IsError:
		return nil, errors.New(joined)
	case len(result.StructuredContent) > 0:
		return result.StructuredContent, nil
	case len(text) < len(result.Content):
		return result.Content, nil
	case json.Valid([]byte(joined)):
		return json.RawMessage(joined), nil
	}
	return joined, nil
}

// schemaArguments writes a JSON schema's fields as a TypeScript type, or as the schema when it has no such form.
func schemaArguments(schema json.RawMessage) string {
	signature, err := codemode.RenderToolSignature(codemode.Tool{Name: "f", InputSchema: schema}, codemode.ToolRenderOptions{InputMaxChars: new(4000)})
	if err != nil {
		return string(schema)
	}
	return strings.TrimSuffix(strings.TrimPrefix(signature, "f(args: "), "): Promise<unknown>;")
}

// schemaAnswer writes an MCP server's output schema as a type, or as unknown when the server gives none.
func schemaAnswer(raw json.RawMessage) string {
	var schema any
	if json.Unmarshal(raw, &schema) != nil {
		return "unknown"
	}
	cut, err := json.Marshal(cutSchema(schema, answerDepth))
	if err != nil {
		return "unknown"
	}
	answer, err := codemode.RenderToolOutputType(cut)
	if err != nil || len(answer) > longestAnswer {
		return "unknown"
	}
	return answer
}

// cutSchema leaves out the fields of objects more than depth levels down.
func cutSchema(node any, depth int) any {
	switch node := node.(type) {
	case []any:
		for i := range node {
			node[i] = cutSchema(node[i], depth)
		}
	case map[string]any:
		if fields, ok := node["properties"].(map[string]any); ok {
			if depth == 0 {
				return map[string]any{"type": "object"}
			}
			for name := range fields {
				fields[name] = cutSchema(fields[name], depth-1)
			}
		}
		for _, key := range []string{"items", "additionalProperties", "anyOf", "oneOf", "allOf"} {
			if inner, ok := node[key]; ok {
				node[key] = cutSchema(inner, depth)
			}
		}
	}
	return node
}

// typeArguments writes a request's fields the same way, each with its description.
func typeArguments(t reflect.Type) string {
	var notes []string
	for _, field := range reflect.VisibleFields(t) {
		if note := field.Tag.Get("desc"); note != "" {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			notes = append(notes, "\n- "+name+": "+note)
		}
	}
	return typeName(t, wholeType) + strings.Join(notes, "")
}

// typeName writes a type. In an answer, objects more than depth levels down are just "object".
func typeName(t reflect.Type, depth int) string {
	switch t {
	case reflect.TypeFor[time.Time]():
		return "string"
	case reflect.TypeFor[json.RawMessage](), reflect.TypeFor[contract.JSONData]():
		return "any"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return typeName(t.Elem(), depth)
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "string"
		}
		return typeName(t.Elem(), depth) + "[]"
	case reflect.Map:
		return "Record<string, " + typeName(t.Elem(), depth) + ">"
	case reflect.Struct:
		if depth == 0 {
			return "object"
		}
		var fields []string
		for _, field := range reflect.VisibleFields(t) {
			name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			kind := typeName(field.Type, depth-1)
			switch pointer := field.Type.Kind() == reflect.Pointer; {
			// A session's own room is the default wherever a request names one.
			case options != "" || depth < 0 && (pointer || field.Type == reflect.TypeFor[contract.RoomID]()):
				name += "?"
			case pointer:
				kind += " | null"
			}
			fields = append(fields, name+": "+kind)
		}
		if len(fields) == 0 {
			return "{}"
		}
		return "{ " + strings.Join(fields, ", ") + " }"
	case reflect.Interface:
		return "any"
	}
	return "number"
}
