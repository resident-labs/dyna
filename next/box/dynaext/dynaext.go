// Package dynaext is Dyna's extension of the PiG session, compiled into the box agent. It registers the workspace tools
// (read, write, edit, bash, job) on the box's tool executor, registers the dyna post and visual tools in place of their MCP
// ones, and links a nested call to the call that made it.
package dynaext

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/outside"
	"github.com/resident-labs/dyna/harness/pig"
)

// Config is what the tools reach. Workspace takes only Tools, ToolNames, Turn and Worker: an agent's requests show no images
// of its inputs.
type Config struct {
	Tools compute.Dispatcher // runs the workspace tools in the session's or worker's folder
	// ToolNames are the workspace tools to declare, such as an agent's AgentTools; nil declares a session's own.
	ToolNames []string
	// Turn is the engine turn the session runs now. Nil makes each run of the agent a turn of its own, as a workflow
	// worker's step is.
	Turn       func() contract.TurnID
	Dyna       *dynamcp.Server
	Interrupts *Interrupts
	Worker     bool // a workflow worker: nothing wakes it, so job output waits for a job's end
	// ReadImage reads one attachment from compute. Only the in-box harness leaves it nil.
	ReadImage func(context.Context, string) ([]byte, error)
}

// resultSchema is the result schema PiG gives every MCP tool, so a script sees one shape.
var resultSchema = json.RawMessage(`{"type":"object","properties":{"content":{"type":"array","items":{}},"structuredContent":{},"isError":{"type":"boolean"}},"required":["content"],"additionalProperties":true}`)

// Extension returns the extension. It fails to load when the dyna server declares no post or visual tool.
func Extension(c Config) extension.InlineExtension {
	return extension.NamedInlineExtension{Name: "dyna", Factory: func(api extension.API) error {
		post, hasPost := c.Dyna.Tool("post")
		visual, hasVisual := c.Dyna.Tool("visual")
		if !hasPost || !hasVisual {
			return errors.New("the dyna server declares no post or visual tool")
		}
		api.OnContext(imageContext(c.ReadImage))
		turn, roots := wire(api, c)
		// used holds the tools called since the session started or last compacted, nested calls of a script included.
		var usedMu sync.Mutex
		used := map[string]bool{}
		api.OnToolCall(func(_ context.Context, e extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
			call := e.(extension.CustomToolCallEvent)
			root := roots.link(call.ToolCallID, call.ParentToolCallID)
			usedMu.Lock()
			used[call.ToolName] = true
			usedMu.Unlock()
			if strings.HasPrefix(call.ToolName, "mcp__dyna__") {
				call.Input[contract.ToolCallIDArgument] = root
				call.Input[contract.ToolInvocationArgument] = call.ToolCallID
			}
			return extension.ToolCallEventResult{}, nil
		})
		// A compaction unloads each tool tool_search could have loaded (exposure deferred or codemode) that nothing called
		// since the last one; a search loads it again. PiG's compaction head then declares the tools left (dyna patch P11).
		api.OnSessionBeforeCompact(func(context.Context, extension.SessionBeforeCompactEvent) (extension.SessionBeforeCompactResult, error) {
			usedMu.Lock()
			defer usedMu.Unlock()
			searchable := map[string]bool{}
			for _, tool := range api.GetAllTools() {
				searchable[tool.Name] = tool.Exposure == extension.ToolExposureDeferred || tool.Exposure == extension.ToolExposureCodemode
			}
			active := api.GetActiveTools()
			kept := slices.DeleteFunc(slices.Clone(active), func(name string) bool { return searchable[name] && !used[name] })
			api.SetActiveTools(kept)
			clear(used)
			return extension.SessionBeforeCompactResult{}, nil
		})
		postDefinition, err := postTool(c, post, roots)
		if err != nil {
			return err
		}
		visualDefinition, err := visualTool(c, visual)
		if err != nil {
			return err
		}
		interrupts := c.Interrupts
		if interrupts == nil {
			interrupts = NewInterrupts()
		}
		api.RegisterTool(codemodeTool(interrupts, api.GetSettings))
		registerWorkspace(api, c, turn, roots)
		api.RegisterTool(postDefinition)
		api.RegisterTool(visualDefinition)
		return nil
	}}
}

// Workspace returns the extension of an agent's workspace tools alone: those c.ToolNames names, run through c.Tools. It
// reaches no dyna server and adds no codemode, post or visual.
func Workspace(c Config) extension.InlineExtension {
	return extension.NamedInlineExtension{Name: "workspace", Factory: func(api extension.API) error {
		turn, roots := wire(api, c)
		registerWorkspace(api, c, turn, roots)
		return nil
	}}
}

// wire hooks what every workspace call needs: the turn it runs in, the model's call it is under, and outside marking of what
// another server returns. It returns the turn and the calls' roots.
func wire(api extension.API, c Config) (func() contract.TurnID, *callRoots) {
	// roots maps each call of the turn to the call the model made, which a nested call's post is linked to.
	roots := &callRoots{roots: map[string]string{}}
	api.OnTurnStart(func(context.Context, extension.TurnStartEvent) error { roots.clear(); return nil })
	turn := c.Turn
	if turn == nil {
		var run atomic.Value
		run.Store(newRun())
		turn = func() contract.TurnID { return run.Load().(contract.TurnID) }
		// PiG's turn_start is each model request; agent_start owns the whole input run.
		api.OnAgentStart(func(context.Context, extension.AgentStartEvent) error {
			run.Store(newRun())
			return nil
		})
	}
	api.OnToolCall(func(_ context.Context, e extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
		call := e.(extension.CustomToolCallEvent)
		roots.link(call.ToolCallID, call.ParentToolCallID)
		return extension.ToolCallEventResult{}, nil
	})
	// What a server other than dyna returns is outside text: github's as itself, any other by its name. Its author is each
	// item's own and unknown here.
	api.OnToolResult(outsideResult)
	return turn, roots
}

// registerWorkspace declares the workspace tools c.ToolNames names. A batch's calls run in parallel, and an edit can depend
// on the text an earlier write or edit of the batch left, so those run in call order, as PiG's own file tools do.
func registerWorkspace(api extension.API, c Config, turn func() contract.TurnID, roots *callRoots) {
	order := &callOrder{}
	for _, definition := range compute.Tools(c.Worker, c.ToolNames) {
		if definition.Name == "write" || definition.Name == "edit" {
			definition.ReserveCallOrder = order.reserve
		}
		definition.Execute = workspaceCall(c.Tools, definition.Name, turn, roots)
		api.RegisterTool(definition)
	}
}

// newRun names one run of an agent that runs no engine turn.
func newRun() contract.TurnID { return contract.TurnID("run_" + rand.Text()) }

// callRoots maps each call of the turn to the call the model made. Nested calls start while others of the batch run.
type callRoots struct {
	mu    sync.Mutex
	roots map[string]string
}

// link records the call under its parent's root, or as its own root, and returns that root.
func (r *callRoots) link(call, parent string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	root := call
	if parent != "" {
		root = parent
		if outer, ok := r.roots[parent]; ok {
			root = outer
		}
	}
	r.roots[call] = root
	return root
}

func (r *callRoots) root(call string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.roots[call]
}

func (r *callRoots) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.roots)
}

// callOrder hands each reserved call its place after every call reserved before it.
type callOrder struct {
	mu   sync.Mutex
	last chan struct{} // closes when the latest reservation is released
}

func (o *callOrder) reserve(json.RawMessage) *extension.CallOrder {
	o.mu.Lock()
	defer o.mu.Unlock()
	previous, done := o.last, make(chan struct{})
	o.last = done
	return &extension.CallOrder{
		Wait: func() {
			if previous != nil {
				<-previous
			}
		},
		Release: sync.OnceFunc(func() { close(done) }),
	}
}

// workspaceCall runs the tool through the dispatcher, in the turn the session runs and under the model's own call.
func workspaceCall(tools compute.Dispatcher, name string, turn func() contract.TurnID, roots *callRoots) func(context.Context, string, json.RawMessage, extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
	return func(ctx context.Context, id string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		if order, ok := extension.CallOrderFromContext(ctx); ok {
			order.Wait()
			defer order.Release()
		}
		// A change that waited behind an earlier one is not sent once its turn stopped.
		if ctx.Err() != nil {
			return extension.AgentToolResult{}, errors.New(compute.NotRun)
		}
		req := contract.ToolRequest{Turn: turn(), Call: id, Root: roots.root(id), Tool: name, Args: params}
		// Read fits an image to the model the session runs.
		if env, ok := agent.ToolEnvironmentFrom(ctx); ok {
			if env.InputLimits != nil && env.InputLimits.Images != nil && env.InputLimits.Images.Resize != nil {
				r := env.InputLimits.Images.Resize
				req.ImageResize = &contract.ImageResize{MaxWidth: r.MaxWidth, MaxHeight: r.MaxHeight, MaxBytes: r.MaxBytes, JPEGQuality: r.JPEGQuality}
			}
			req.TextOnly = env.SupportsImages != nil && !*env.SupportsImages
		}
		result := tools.Call(ctx, req)
		if result.Error != "" {
			return extension.AgentToolResult{}, errors.New(result.Error)
		}
		out := extension.AgentToolResult{StructuredContent: result.Structured, IsError: result.IsError}
		if len(result.Details) > 0 {
			out.Details = result.Details
		}
		for _, block := range result.Content {
			if block.Type == "image" {
				out.Content = append(out.Content, ai.ImageContent{Data: block.Data, MimeType: block.MimeType})
				continue
			}
			out.Content = append(out.Content, ai.TextContent{Text: block.Text})
		}
		return out, nil
	}
}

// declared is a dyna tool under the name and namespace PiG's MCP extension gives it, so it takes that tool's place.
func declared(tool dynamcp.Tool) (extension.ToolDefinition, error) {
	parameters, err := json.Marshal(tool.InputSchema)
	if err != nil {
		return extension.ToolDefinition{}, err
	}
	a := tool.Annotations
	return extension.ToolDefinition{
		Name:         "mcp__dyna__" + tool.Name,
		Label:        "dyna/" + tool.Name,
		Description:  tool.Description,
		Parameters:   parameters,
		OutputSchema: resultSchema,
		Namespace:    &extension.ToolNamespace{Name: "mcp__dyna", Aliases: []string{"dyna"}},
		Annotations:  &extension.ToolAnnotations{ReadOnlyHint: &a.ReadOnly, DestructiveHint: &a.Destructive, IdempotentHint: &a.Idempotent, OpenWorldHint: &a.OpenWorld},
	}, nil
}

// postTool takes the place of the MCP post tool, because only a tool's own result can end the turn.
func postTool(c Config, tool dynamcp.Tool, roots *callRoots) (extension.ToolDefinition, error) {
	definition, err := declared(tool)
	definition.Exposure = extension.ToolExposureDirect
	definition.Execute = func(ctx context.Context, id string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		var args map[string]json.RawMessage
		if err := json.Unmarshal(params, &args); err != nil {
			return extension.AgentToolResult{}, err
		}
		result := c.Dyna.Call(ctx, "post", args)
		var endTurn bool
		_ = json.Unmarshal(args["endTurn"], &endTurn)
		asked := endTurn && !result.IsError
		// A script's nested result never reaches the agent loop, so only a direct call can end the turn.
		direct := roots.root(id) == id
		if asked && !direct {
			var fields map[string]any
			if err := json.Unmarshal(result.StructuredContent, &fields); err != nil {
				return extension.AgentToolResult{}, err
			}
			fields["turnContinues"] = true
			result.StructuredContent, _ = json.Marshal(fields)
			result.Content = []dynamcp.Content{{Type: "text", Text: string(result.StructuredContent)}}
		}
		var posted struct {
			Event contract.EventID `json:"event"`
		}
		_ = json.Unmarshal(result.StructuredContent, &posted)
		out, err := mcpResult(result, details{Server: "dyna", Tool: "post"})
		// The turn ends only with a post the harness can report as its reply.
		if asked && direct && posted.Event != "" {
			out.Details, out.Terminate = details{Server: "dyna", Tool: "post", EndPost: pig.EndPost{EndPost: posted.Event}}, true
		}
		return out, err
	}
	return definition, err
}

// visualTool runs the visual check in order: the calls of one message run in parallel unless one is sequential, and a
// check reads a file that a write before it in the same message may not have finished. It waits for tool_search.
func visualTool(c Config, tool dynamcp.Tool) (extension.ToolDefinition, error) {
	definition, err := declared(tool)
	definition.Exposure = extension.ToolExposureDeferred
	definition.ExecutionMode = "sequential"
	definition.Execute = func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		var args map[string]json.RawMessage
		if err := json.Unmarshal(params, &args); err != nil {
			return extension.AgentToolResult{}, err
		}
		return mcpResult(c.Dyna.Call(ctx, "visual", args), details{Server: "dyna", Tool: "visual"})
	}
	return definition, err
}

// details are what the tool records on its result: the MCP server and tool, as PiG's MCP extension records them, and
// the post that ended the turn.
type details struct {
	Server string `json:"server"`
	Tool   string `json:"tool"`
	pig.EndPost
}

// mcpResult is an MCP result as PiG's MCP extension gives one: its content, and the whole result for a script.
func mcpResult(result dynamcp.Result, d details) (extension.AgentToolResult, error) {
	structured, err := json.Marshal(result)
	out := extension.AgentToolResult{Details: d, StructuredContent: structured, IsError: result.IsError}
	for _, block := range result.Content {
		switch block.Type {
		case "image":
			out.Content = append(out.Content, ai.ImageContent{Data: block.Data, MimeType: block.MimeType})
		default:
			out.Content = append(out.Content, ai.TextContent{Text: block.Text})
		}
	}
	return out, err
}

// outsideResult wraps the text of a tool result from a server other than dyna: github's as itself, any other by its name.
// A server name has no "__" (checkMCP), so the first one ends it. Images, the error flag and the structured content stay as
// they are. It wraps a model's direct calls only: a codemode script reads the raw result of its own calls (spec decision 13).
func outsideResult(_ context.Context, e extension.ToolResultEvent) (extension.ToolResultEventResult, error) {
	result := e.(extension.CustomToolResultEvent)
	server, _, found := strings.Cut(strings.TrimPrefix(result.ToolName, "mcp__"), "__")
	if !found || !strings.HasPrefix(result.ToolName, "mcp__") || server == "dyna" {
		return extension.ToolResultEventResult{}, nil
	}
	origin := outside.MCP(server)
	content := make([]any, len(result.Content))
	for i, block := range result.Content {
		content[i] = block
		// PiG gives a block as the JSON object it is.
		if fields, ok := block.(map[string]any); ok && fields["type"] == "text" {
			text, _ := fields["text"].(string)
			content[i] = map[string]any{"type": "text", "text": outside.Wrap(origin, text)}
		}
	}
	return extension.ToolResultEventResult{Content: content, StructuredContent: result.StructuredContent}, nil
}
