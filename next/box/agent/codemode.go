package agent

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// Codemode: exec runs a script the agent wrote, in the sandbox workflow scripts run in. Every tool is a function in it, and
// each call goes the way the agent's own call or dyna command would, with the same rights.

const (
	codemodeAPI    = "tools, dyna, mcp, ALL_TOOLS, text, image, notify, clock, store, load, console, exit"
	codemodeMemory = 256 << 20
	storeLimit     = 256 << 10 // characters of keys and JSON that store keeps
	longestSleep   = 12 * time.Hour
	keptCalls      = 256  // calls a script's transcript row lists, as many as the reader shows
	answerDepth    = 2    // levels of objects that ALL_TOOLS shows of an answer
	wholeType      = -1   // a request's type, with every level
	longestAnswer  = 1500 // characters of an MCP tool's output type
	keptArgument   = 200  // bytes of each text argument it keeps

	oldBox = "This box started before codemode, so it can't run exec. It needs a restart: ask the user or your parent to run `dyna session refresh` for you."
)

//go:embed codemode_prelude.js
var codemodePrelude string

// execTool is exec as the agent sees it. It runs in the box, like the workspace tools.
func execTool(workspace compute.Dispatcher) compute.Tool {
	return compute.Tool{ToolDefinition: extension.ToolDefinition{
		Name:          contract.ExecTool,
		Label:         contract.ExecTool,
		PromptSnippet: "Run JavaScript that calls any Dyna tool",
		Description: "Runs JavaScript in your box. Everything Dyna can do is an async function here, and only what you return or pass to `text()` or `image()` comes back to you.\n\n" +
			"```\ntools    bash  job  read  write  edit\ndyna     every dyna command, such as dyna.pr.open({...})\nmcp      your room's MCP tools, as mcp.SERVER.TOOL({...})\nclock    now  sleep\n```\n\n" +
			"- `ALL_TOOLS` lists every function with its description, arguments and what it returns. Filter it, because it's long.\n" +
			"- Each function takes one object and returns one. A failed call throws, but a command's exit code doesn't.\n" +
			"- Tool calls in one message can run together. If a command creates a file, await it before reading the file in the same script. Use Promise.all only for independent calls.\n" +
			"- After 30 seconds, or when the user writes to you, the script keeps running and you get the result when it ends.\n" +
			"- `clock.sleep(ms)` waits without using tokens, for 12 hours at most. Your box stays on meanwhile, so use a subscription for longer waits.\n" +
			"- `notify(text)` shows you something while the script keeps going. `store(key, value)` and `load(key)` keep small values for later scripts.\n" +
			"- Write shell commands with `String.raw`, so JavaScript leaves backslashes alone.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":"The script. Top-level await works"},"title":{"type":"string","description":"What the script is for, in a few words"}},"required":["code"]}`),
	}, Run: func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		result := workspace.Call(ctx, req)
		if strings.HasPrefix(result.Error, compute.UnknownTool) {
			result.Error = oldBox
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

	run func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error)
}

// codemodeTool runs exec calls in the box.
type codemodeTool struct {
	files     compute.Dispatcher // read, write and edit, in the session's folder
	jobs      *shell.Server
	socket    func(turn contract.TurnID, call, root string) (*compute.SessionCallSocket, error)
	computer  computer.Agent
	dir       string // where relative paths start
	storePath string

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
	req    contract.ToolRequest
	socket string
	engine *Client // the script's own socket, bound to its call
	out    io.Writer

	mu     sync.Mutex
	asleep int // clock.sleep calls running
	busy   int // other calls running
	next   int
	calls  []*scriptCallRecord
	images []contract.ToolContent
}

func (t *codemodeTool) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	var args struct{ Code, Title string }
	if err := json.Unmarshal(req.Args, &args); err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	if strings.TrimSpace(args.Code) == "" {
		return contract.ToolResult{Error: "code is required (fields: code, title)"}
	}
	socket, err := t.socket(req.Turn, req.Call, req.Root)
	if err != nil {
		return contract.ToolResult{Error: "the call socket did not start, so the script did not run: " + err.Error()}
	}
	r := &scriptRun{tool: t, req: req, socket: socket.Socket, engine: NewClient(socket.Socket)}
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
	r.mu.Lock()
	defer r.mu.Unlock()
	details, err := json.Marshal(map[string]any{"calls": r.calls})
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	// The script only exits nonzero on failure. Individual shell exit codes are data for it.
	return contract.ToolResult{Content: append([]contract.ToolContent{{Type: "text", Text: text}}, r.images...), Details: details, TaskCompleted: completed, IsError: answer.ExitCode != nil && *answer.ExitCode != 0}
}

// execute runs the script and returns its exit code. What goes wrong ends its output.
func (r *scriptRun) execute(ctx context.Context, code string) int {
	functions := slices.Concat(workspaceFunctions(r.tool.files), dynaFunctions(), r.mcpFunctions(ctx))
	names, err := json.Marshal(functions)
	if err != nil {
		return r.fail(err.Error())
	}
	saved, err := r.tool.readStore()
	if err != nil {
		return r.fail("reading what earlier scripts stored: " + err.Error())
	}
	stored, err := json.Marshal(saved)
	if err != nil {
		return r.fail(err.Error())
	}
	// A call goes on until ctx ends it, and the sandbox returns only once every call has, so one that is slow to stop is left
	// behind.
	detached := func(ctx context.Context, call func() (any, error)) (json.RawMessage, error) {
		type outcome struct {
			value json.RawMessage
			err   error
		}
		done := make(chan outcome, 1)
		go func() {
			value, err := call()
			if err != nil {
				done <- outcome{err: err}
				return
			}
			data, err := json.Marshal(value)
			done <- outcome{data, err}
		}()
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
	value, failure, err := runScriptVM(ctx, code, codemodeAPI, codemodePrelude, []string{"host.call", "host.emit", string(names), string(stored), fmt.Sprint(storeLimit)}, codemodeMemory, globals)
	switch {
	case ctx.Err() != nil:
		return r.fail("The script was stopped.")
	case err != nil:
		return r.fail(err.Error())
	case failure != nil:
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
		return nil, sleep(ctx, args)
	}
	i := slices.IndexFunc(functions, func(f scriptFunction) bool { return f.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("%s does not exist", name)
	}
	var fields map[string]any
	if json.Unmarshal(args, &fields) != nil {
		return nil, fmt.Errorf("%s takes one object: %s", name, functions[i].Arguments)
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

func sleep(ctx context.Context, raw json.RawMessage) error {
	var args struct{ MS *float64 }
	if err := json.Unmarshal(raw, &args); err != nil || args.MS == nil || *args.MS < 0 {
		return errors.New("clock.sleep(ms) takes a number of milliseconds")
	}
	if *args.MS > float64(longestSleep.Milliseconds()) {
		return errors.New("clock.sleep waits 12 hours at most. Use a subscription for longer: dyna.subscription.add")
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
	result := r.tool.files.Call(ctx, r.request("read", args))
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
	"bash":  typeName(reflect.TypeFor[bashAnswer](), answerDepth),
	"job":   typeName(reflect.TypeFor[shell.Result](), answerDepth) + " | " + typeName(reflect.TypeFor[shell.Jobs](), answerDepth) + " for list",
}

// workspaceFunctions are the workspace tools. Bash waits for its command to end.
func workspaceFunctions(files compute.Dispatcher) []scriptFunction {
	var functions []scriptFunction
	for _, tool := range compute.Tools(files, false, nil) {
		description := tool.Description
		if tool.Name == "bash" {
			description = "Runs a command with bash in your box, or on another machine with host, and waits until it ends. A failed command doesn't throw, so check exit_code."
		}
		functions = append(functions, scriptFunction{Name: "tools." + tool.Name, Description: description, Arguments: schemaArguments(tool.Parameters), Returns: workspaceReturns[tool.Name], run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
			args, err := sandboxmcp.Arguments(tool, args)
			if err != nil {
				return nil, err
			}
			switch tool.Name {
			case "bash":
				run := shell.Run{CallID: r.req.Root, Env: []string{"DYNA_SOCKET=" + r.socket}}
				if err := json.Unmarshal(args, &run); err != nil {
					return nil, err
				}
				if run.Host == "" {
					run.Cwd = r.tool.path(run.Cwd)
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
				return r.tool.jobs.Job(ctx, call)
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

func (t *codemodeTool) path(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(t.dir, path)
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
	add := func(tool, name string, cli []string, help string, request reflect.Type, returns string, run func(ctx context.Context, r *scriptRun, input any) (any, error)) {
		arguments := typeArguments(request)
		functions = append(functions, scriptFunction{Name: functionName(tool, name, cli), Description: help, Arguments: arguments, Returns: returns, run: func(ctx context.Context, r *scriptRun, args json.RawMessage) (any, error) {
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
			add(a.Tool, a.Name, a.CLI, a.Help, a.Request, typeName(contract.ResponseTypes[row.Method], answerDepth), func(ctx context.Context, r *scriptRun, input any) (any, error) {
				var body any = input
				var err error
				if a.Op != "" {
					body = map[string]any{"operation": map[string]any{"kind": a.Op, "args": input}}
				}
				// Some actions name files, which the box reads.
				switch in := input.(type) {
				case *tools.PostInput:
					for i := range in.Paths {
						in.Paths[i] = r.tool.path(in.Paths[i])
					}
					if in.HTML != "" {
						in.HTML = r.tool.path(in.HTML)
					}
					body, err = post.Prepare(ctx, *in, func(ctx context.Context, path string) (contract.Attachment, error) {
						return post.UploadHTTP(ctx, r.engine.http, in.Room, path)
					})
				case *tools.ImageSaveInput:
					var archive []byte
					archive, err = skills.PackFolder(in.Path, r.tool.dir)
					body = contract.ImageSaveRequest{Name: in.Name, Archive: archive, Room: in.Room}
				case *tools.SkillSaveInput:
					var save contract.SkillSaveRequest
					save, err = skills.Request(in.Path, r.tool.dir, in.Room, in.Global)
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
		add(a.Tool, a.Name, a.CLI, a.Help, a.Request, typeName(returns, answerDepth), func(ctx context.Context, r *scriptRun, input any) (any, error) {
			if preview, ok := input.(*tools.PreviewRequest); ok {
				doc, err := visual.ReadHTML(r.tool.path(preview.File))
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
