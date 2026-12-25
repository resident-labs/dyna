// Package compute runs a box's workspace tools: its files (read, write, edit, grep, find, ls) and its shell (bash, job). Every model
// harness reaches them through a Dispatcher, so PiG and an ACP agent's MCP server make the same calls with the same
// results, and a call names no folder of its own: the scope it runs in is bound outside it.
package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
)

// Dispatcher runs one tool user's workspace tool calls: a harness's side of the executor, in this box or across a
// transport.
type Dispatcher interface {
	Call(context.Context, contract.ToolRequest) contract.ToolResult
}

// SessionCallSocket is a per-bash-invocation CLI socket bound to (turn, call, root) outside the shell process.
type SessionCallSocket struct {
	Socket string
	// Seal ends foreground signal eligibility and returns the engine-verified task completion recorded during the call.
	Seal func() (taskCompleted contract.TurnID)
	// Close closes and removes the socket once the spawned process exits.
	Close func()
}

// Executor runs the workspace tool calls of every tool user in its box on the box's one job server.
type Executor struct {
	// AgentShell is what runs ahead of each of a workflow agent's commands: its CLI socket, bound to the agent and closed
	// when ctx ends, and the build lock's shims. Nil runs no agent's command.
	AgentShell func(ctx context.Context, agent contract.AgentID) (string, error)
	// SessionShell opens a per-bash-call CLI proxy socket for a session's local bash command so task completion and tool call
	// attribution are bound outside the shell environment and stdout.
	SessionShell func(turn contract.TurnID, call, root string) (*SessionCallSocket, error)
	// MCPMount is the box's public read-only mcpfs path (default "/box/mcp"), checked on workflow-agent file calls.
	MCPMount string
	// MCPRunDir is the resolved recursive-bind mount root (default "/run/dyna/mcpfs"), also checked on workflow-agent file calls.
	MCPRunDir string

	shell *shell.Server

	mu sync.Mutex
	// files holds PiG's file tools for each folder a scope starts relative paths from.
	files     map[string]map[string]extension.ToolDefinition
	mutations sync.Map // resolved path -> chan struct{}, closed when a write or edit returns
	// readers remember, for each recent turn, the running jobs whose output it already read.
	readers map[contract.TurnID]*shell.OutputReader
	turns   []contract.TurnID // the readers' turns, oldest first
}

// keptTurns bounds the turns whose job reads an executor remembers. A forgotten turn's next output check waits again.
const keptTurns = 64

// New returns the executor of the box whose job server is jobs.
func New(jobs *shell.Server) *Executor {
	return &Executor{shell: jobs, files: map[string]map[string]extension.ToolDefinition{}, readers: map[contract.TurnID]*shell.OutputReader{}}
}

// Bind is the dispatcher of the tool user whose calls run in scope.
func (e *Executor) Bind(scope contract.ToolScope) Dispatcher { return bound{e, scope} }

type bound struct {
	e     *Executor
	scope contract.ToolScope
}

func (b bound) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	return b.e.Call(ctx, b.scope, req)
}

// NotRun is the answer to a call whose turn stopped before it began, such as a write that waited behind an earlier one.
const NotRun = "The turn was stopped before this call began, so it did not run."

// Call runs one call in scope, if the scope grants its tool. It takes only the cancellation of ctx, as a call that crossed
// a transport would: what the caller's context carries, such as its harness's working folder, does not reach the tool. A
// call whose ctx has ended does nothing.
func (e *Executor) Call(ctx context.Context, scope contract.ToolScope, req contract.ToolRequest) contract.ToolResult {
	granted := scope.Tools
	if granted == nil {
		granted = contract.CoreTools
	}
	if !slices.Contains(granted, req.Tool) {
		return contract.ToolResult{Error: "Unknown tool. Valid tools: " + strings.Join(granted, ", ")}
	}
	detached, cancel := context.WithCancel(context.Background())
	defer context.AfterFunc(ctx, cancel)()
	defer cancel()
	if ctx.Err() != nil {
		return contract.ToolResult{Error: NotRun}
	}
	ctx = detached
	args := req.Args
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	switch req.Tool {
	case "bash":
		// An agent's bash is PiG's own, as an agent in the box runs it: it waits for the command, which runs no host and
		// leaves no job, with the agent's socket and shims ahead of it.
		if scope.Tools != nil {
			if e.AgentShell == nil || scope.Agent == "" {
				return contract.ToolResult{Error: "this box has no CLI socket for the agent's commands, so the command did not run"}
			}
			prefix, err := e.AgentShell(ctx, scope.Agent)
			if err != nil {
				return contract.ToolResult{Error: "the agent's CLI socket did not start, so the command did not run: " + err.Error()}
			}
			return execute(ctx, coding.CreateBashToolDefinition(scope.Dir, &coding.BashToolOptions{CommandPrefix: prefix}), req, args)
		}
		var run shell.Run
		if err := json.Unmarshal(args, &run); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		run.CallID = req.Root
		// A host starts from its login folder; in the box a relative cwd starts from the scope's folder.
		if run.Host == "" && !filepath.IsAbs(run.Cwd) {
			run.Cwd = filepath.Join(scope.Dir, run.Cwd)
		}
		var callSock *SessionCallSocket
		if run.Host == "" && e.SessionShell != nil {
			var err error
			callSock, err = e.SessionShell(req.Turn, req.Call, req.Root)
			if err != nil {
				return contract.ToolResult{Error: "the CLI call socket did not start, so the command did not run: " + err.Error()}
			}
			run.Env = []string{"DYNA_SOCKET=" + callSock.Socket}
			run.OnExit = callSock.Close
		}
		answer, err := e.shell.Run(ctx, run)
		var taskCompleted contract.TurnID
		if callSock != nil {
			taskCompleted = callSock.Seal()
		}
		if err != nil && ctx.Err() != nil {
			return contract.ToolResult{Error: shell.AbortedNote}
		}
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		answer.Waits = scope.Worker
		out := jobResult(answer, true)
		out.TaskCompleted = taskCompleted
		return out
	case "job":
		var call shell.JobCall
		if err := json.Unmarshal(args, &call); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		var answer any
		var err error
		if scope.Worker && call.Action == "output" {
			answer, err = e.shell.AwaitEnd(ctx, call.Job)
		} else {
			answer, err = e.reader(req.Turn).Job(ctx, e.shell, call)
		}
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		if result, ok := answer.(shell.Result); ok {
			return jobResult(result, false)
		}
		text, structured, err := shell.FormatJobs(answer.(shell.Jobs))
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: text}}, Structured: structured}
	}
	if scope.Agent != "" {
		normalizedArgs, err := e.checkAgentFileScope(scope, req.Tool, args)
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		args = normalizedArgs
	}
	e.mu.Lock()
	files, ok := e.files[scope.Dir]
	if !ok {
		files = fileTools(scope.Dir)
		e.files[scope.Dir] = files
	}
	e.mu.Unlock()
	if req.Tool == "write" || req.Tool == "edit" {
		return e.mutate(ctx, scope.Dir, files[req.Tool], req, args)
	}
	return execute(ctx, files[req.Tool], req, args)
}

func (e *Executor) checkAgentFileScope(scope contract.ToolScope, tool string, args json.RawMessage) (json.RawMessage, error) {
	mount := e.MCPMount
	if mount == "" {
		mount = "/box/mcp"
	}
	runDir := e.MCPRunDir
	if runDir == "" {
		runDir = "/run/dyna/mcpfs"
	}
	roots := []string{filepath.Clean(mount)}
	if r := resolvePathBestEffort(mount); r != roots[0] {
		roots = append(roots, r)
	}
	for _, extra := range []string{filepath.Clean(runDir), resolvePathBestEffort(runDir)} {
		if !slices.Contains(roots, extra) {
			roots = append(roots, extra)
		}
	}
	var rawMap map[string]json.RawMessage
	_ = json.Unmarshal(args, &rawMap)
	var rawPath string
	hasPath := false
	if rawMap != nil {
		if pathJSON, ok := rawMap["path"]; ok {
			if err := json.Unmarshal(pathJSON, &rawPath); err == nil && rawPath != "" {
				hasPath = true
			}
		}
	}
	p, perr := normalizePiGPath(rawPath, scope.Dir)
	if perr != nil {
		return nil, perr
	}
	cleaned := filepath.Clean(p)
	resolved := resolvePathBestEffort(p)
	for _, root := range roots {
		for _, candidate := range []string{cleaned, resolved} {
			rel, err := filepath.Rel(root, candidate)
			inside := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
			if inside {
				if tool == "write" || tool == "edit" {
					return nil, fmt.Errorf("%s is read-only", root)
				}
				if isReadOnlyAgent(scope.Tools) {
					return nil, fmt.Errorf("a read-only workflow agent cannot read %s", root)
				}
				goto allowed
			}
			// Read-only workflow agents must not traverse a parent directory (e.g. /box or /run/dyna)
			// with recursive tools (grep, find, ls) into /box/mcp or /run/dyna/mcpfs.
			if isReadOnlyAgent(scope.Tools) && (tool == "grep" || tool == "find" || tool == "ls") {
				if parentRel, perr := filepath.Rel(candidate, root); perr == nil && parentRel != ".." && !strings.HasPrefix(parentRel, ".."+string(filepath.Separator)) {
					return nil, fmt.Errorf("a read-only workflow agent cannot search or list %s because it contains %s; narrow the path (for example %s)", candidate, root, scope.Dir)
				}
			}
		}
	}
allowed:
	if hasPath {
		if encoded, err := json.Marshal(cleaned); err == nil {
			rawMap["path"] = encoded
			if rewritten, err := json.Marshal(rawMap); err == nil {
				return rewritten, nil
			}
		}
	}
	return args, nil
}

// normalizeUnicodeSpaces mirrors PiG's resolvepath.NormalizeUnicodeSpaces, converting
// non-standard Unicode spaces (NBSP, thin space, etc.) to ASCII space without trimming.
func normalizeUnicodeSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\u00A0' || r == '\u1680' || (r >= '\u2000' && r <= '\u200A') || r == '\u202F' || r == '\u205F' || r == '\u3000' || r == '\uFEFF':
			return ' '
		default:
			return r
		}
	}, s)
}

// normalizePiGPath mirrors PiG's resolveToCwd path normalization (@ prefix stripping,
// Unicode space normalization without TrimSpace, file:// URL decoding, ~ home expansion,
// and relative resolution against cwd) so checked and executed paths are identical.
func normalizePiGPath(raw, cwd string) (string, error) {
	if raw == "" {
		return filepath.Clean(cwd), nil
	}
	p := normalizeUnicodeSpaces(strings.TrimPrefix(raw, "@"))
	if strings.HasPrefix(p, "file://") {
		u, err := url.Parse(p)
		if err != nil || u.Path == "" {
			return "", fmt.Errorf("invalid file URL path %q", raw)
		}
		p = u.Path
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p), nil
}

// ResolvePathBestEffort resolves symlinks along the deepest existing prefix of p.
func ResolvePathBestEffort(p string) string { return resolvePathBestEffort(p) }

func isReadOnlyAgent(tools []string) bool {
	return !slices.Contains(tools, "write") && !slices.Contains(tools, "edit") && !slices.Contains(tools, "bash")
}

// resolvePathBestEffort resolves symlinks along the deepest existing prefix of p so symlinks
// pointing into /box/mcp (including nonexistent targets inside it) cannot bypass scope checks.
func resolvePathBestEffort(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	cur := cleaned
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
	}
}

// execute runs one of PiG's tools: a file tool rooted at the scope's folder, or an agent's bash.
func execute(ctx context.Context, tool extension.ToolDefinition, req contract.ToolRequest, args json.RawMessage) contract.ToolResult {
	// Edit takes the shapes models send besides its own, as PiG's agent loop prepares them before a call.
	if tool.PrepareArguments != nil {
		prepared, err := tool.PrepareArguments(args)
		if err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		args = prepared
	}
	// Read shrinks an image to the model's limit, and says when the model will not see it.
	var env agent.ToolEnvironment
	if r := req.ImageResize; r != nil {
		resize := &ai.ModelImageResizeOptions{MaxWidth: r.MaxWidth, MaxHeight: r.MaxHeight, MaxBytes: r.MaxBytes, JPEGQuality: r.JPEGQuality}
		env.InputLimits = &ai.ModelInputLimits{Images: &ai.ModelImageInputLimits{Resize: resize}}
	}
	if req.TextOnly {
		env.SupportsImages = new(false)
	}
	ctx = agent.WithToolEnvironment(ctx, env)
	res, err := tool.Execute(ctx, req.Call, args, nil)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	out := contract.ToolResult{Structured: res.StructuredContent, IsError: res.IsError}
	if res.Details != nil {
		if out.Details, err = json.Marshal(res.Details); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
	}
	for _, block := range res.Content {
		switch c := block.(type) {
		case ai.TextContent:
			out.Content = append(out.Content, contract.ToolContent{Type: "text", Text: c.Text})
		case ai.ImageContent:
			out.Content = append(out.Content, contract.ToolContent{Type: "image", Data: c.Data, MimeType: c.MimeType})
		default:
			return contract.ToolResult{Error: fmt.Sprintf("%s returned a %T block", req.Tool, block)}
		}
	}
	return out
}

// reader is the turn's job output reader. A new turn's reader replaces the oldest once keptTurns are held.
func (e *Executor) reader(turn contract.TurnID) *shell.OutputReader {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.readers[turn]; ok {
		return r
	}
	if len(e.turns) == keptTurns {
		delete(e.readers, e.turns[0])
		e.turns = e.turns[1:]
	}
	r := &shell.OutputReader{}
	r.Reset()
	e.readers[turn] = r
	e.turns = append(e.turns, turn)
	return r
}

// jobResult is one job's state. A nonzero exit is not a tool error, since grep finding nothing is one: the text says the code.
func jobResult(answer shell.Result, moved bool) contract.ToolResult {
	text, structured, err := shell.FormatResult(answer, moved)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: text}}, Structured: structured}
}

// jobSchema is what bash and job give a script. A script reads the whole output here, and the model reads the text.
var jobSchema = json.RawMessage(`{"type":"object","properties":{"output":{"type":"string"},"job":{"type":"string"},"running":{"type":"boolean"},"status":{"type":"string"},"exit_code":{"type":"number"},"message_arrived":{"type":"boolean"},"wake_skipped":{"type":"boolean"},"interrupt":{"type":"object","properties":{"kind":{"type":"string"},"name":{"type":"string"}}},"jobs":{"type":"array","items":{}}},"additionalProperties":false}`)

// Tool is one entry of an agent's tool list: what the model sees, and the function that runs it. The agent's MCP server
// (sandboxmcp) serves the list to every harness. The definition's Execute stays nil.
type Tool struct {
	extension.ToolDefinition
	Run func(context.Context, contract.ToolRequest) contract.ToolResult
}

// Names are the tools' names, in order.
func Names(tools []Tool) []string {
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

// Tools are the workspace tools names grants, in that order, which run through d; nil names are a session's own: read,
// write, edit, bash and job. A workflow agent's grant declares PiG's own bash. A workflow worker's job tool says that
// output waits for the job's end.
func Tools(d Dispatcher, worker bool, names []string) []Tool {
	all := fileTools(".")
	jobDescription := shell.JobDescription
	if worker {
		jobDescription = shell.WorkerJobDescription
	}
	all["bash"] = extension.ToolDefinition{Name: "bash", Label: "bash", Description: shell.BashDescription, PromptSnippet: "Run bash commands, here or on a host", Parameters: json.RawMessage(shell.BashParameters), OutputSchema: jobSchema}
	if names != nil {
		// A workflow agent's bash is PiG's own, as in the box: no host, no job, and its socket ahead of each command.
		all["bash"] = coding.CreateBashToolDefinition(".", nil)
	}
	all["job"] = extension.ToolDefinition{Name: "job", Label: "job", Description: jobDescription, PromptSnippet: "Read, stop or list background jobs", Parameters: json.RawMessage(shell.JobParameters), OutputSchema: jobSchema}
	if names == nil {
		names = contract.CoreTools
	}
	var tools []Tool
	for _, name := range names {
		definition := all[name]
		definition.Execute = nil
		tools = append(tools, Tool{definition, d.Call})
	}
	return tools
}

// fileDescriptions are what Dyna tells an agent about the file tools, in place of PiG's own text.
var fileDescriptions = map[string]string{
	"read":  "Reads a file from your box.\n- Shows up to 1,000 lines or 25 KB, whichever comes first. Use offset and limit to continue, or to read only the part you need.\n- Shows images (jpg, png, gif, webp, bmp) as pictures.\n- Read a file before you change it. You don't need to read it again afterwards, because a failed edit gives an error.",
	"write": "Creates a file or replaces all of it, and creates missing folders. Read an existing file before you replace it. For partial changes, use edit.",
	"edit":  "Replaces exact text in one file.\n- Each oldText must match the file exactly, including indentation, and appear only once. Include a neighboring line if it doesn't.\n- Put all changes to a file in one call. Each is matched against the file as it was before the call, so they can't overlap. Merge changes to the same or neighboring lines into one.\n- Keep oldText as short as you can while it's still unique.",
}

// fileTools are PiG's file tools rooted at dir, read capped as a PiG session caps it. grep and find take rg and fd from PATH.
func fileTools(dir string) map[string]extension.ToolDefinition {
	definitions := []extension.ToolDefinition{coding.CreateReadToolDefinition(dir, &coding.ReadToolOptions{MaxLines: pig.ReadMaxLines, MaxBytes: pig.ReadMaxBytes}), coding.CreateWriteToolDefinition(dir, nil), coding.CreateEditToolDefinition(dir, nil), coding.CreateGrepToolDefinition(dir, nil), coding.CreateFindToolDefinition(dir, nil), coding.CreateLsToolDefinition(dir, nil)}
	tools := map[string]extension.ToolDefinition{}
	for _, definition := range definitions {
		if text := fileDescriptions[definition.Name]; text != "" {
			definition.Description = text
		}
		tools[definition.Name] = definition
	}
	return tools
}
