// Package dynaext registers an agent's tool list in PiG.
package dynaext

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
)

// Config binds a tool list to a session or workflow agent.
type Config struct {
	Tools  []compute.Tool
	Turn   func() contract.TurnID // the engine turn, or workflow agent call, that runs now
	Worker bool                   // a workflow worker, whose prompts carry no attachments
	// ReadImage reads one attachment from compute. Only the in-box harness leaves it nil.
	ReadImage func(context.Context, string) ([]byte, error)
	// OnTaskCompleted records an engine-verified goal.done task completion returned on a workspace ToolResult.
	OnTaskCompleted func(contract.TurnID)
}

// Workspace registers the tools of the list.
func Workspace(c Config) extension.InlineExtension {
	return extension.NamedInlineExtension{Name: "workspace", Factory: func(api extension.API) error {
		if !c.Worker {
			api.OnContext(imageContext(c.ReadImage))
		}
		registerWorkspace(api, c, wire(api))
		return nil
	}}
}

// wire tracks the model call that owns each workspace request.
func wire(api extension.API) *callRoots {
	// roots maps each call of the turn to the call the model made, which a nested call's post is linked to.
	roots := &callRoots{roots: map[string]string{}}
	api.OnTurnStart(func(context.Context, extension.TurnStartEvent) error { roots.clear(); return nil })
	api.OnToolCall(func(_ context.Context, e extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
		call := e.(extension.CustomToolCallEvent)
		roots.link(call.ToolCallID, call.ParentToolCallID)
		return extension.ToolCallEventResult{}, nil
	})
	return roots
}

// registerWorkspace declares c.Tools. A batch's calls run in parallel, and an edit can depend
// on the text an earlier write or edit of the batch left, so those run in call order, as PiG's own file tools do.
func registerWorkspace(api extension.API, c Config, roots *callRoots) {
	order := &callOrder{}
	for _, tool := range c.Tools {
		definition := tool.ToolDefinition
		if definition.Name == "write" || definition.Name == "edit" {
			definition.ReserveCallOrder = order.reserve
		}
		definition.Execute = workspaceCall(tool, c.Turn, roots, c.OnTaskCompleted)
		api.RegisterTool(definition)
	}
}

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

// workspaceCall runs the tool in the turn the session runs and under the model's own call.
func workspaceCall(tool compute.Tool, turn func() contract.TurnID, roots *callRoots, onTaskCompleted func(contract.TurnID)) func(context.Context, string, json.RawMessage, extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
	return func(ctx context.Context, id string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		if order, ok := extension.CallOrderFromContext(ctx); ok {
			order.Wait()
			defer order.Release()
		}
		// A change that waited behind an earlier one is not sent once its turn stopped.
		if ctx.Err() != nil {
			return extension.AgentToolResult{}, errors.New(compute.NotRun)
		}
		root := roots.root(id)
		req := contract.ToolRequest{Turn: turn(), Call: id, Root: root, Tool: tool.Name, Args: params, CanEndTurn: tool.Name == "bash" && root == id}
		// Read fits an image to the model the session runs.
		if env, ok := agent.ToolEnvironmentFrom(ctx); ok {
			if env.InputLimits != nil && env.InputLimits.Images != nil && env.InputLimits.Images.Resize != nil {
				r := env.InputLimits.Images.Resize
				req.ImageResize = &contract.ImageResize{MaxWidth: r.MaxWidth, MaxHeight: r.MaxHeight, MaxBytes: r.MaxBytes, JPEGQuality: r.JPEGQuality}
			}
			req.TextOnly = env.SupportsImages != nil && !*env.SupportsImages
		}
		result := tool.Run(ctx, req)
		if result.Error != "" {
			return extension.AgentToolResult{}, errors.New(result.Error)
		}
		if result.TaskCompleted != "" && onTaskCompleted != nil {
			onTaskCompleted(result.TaskCompleted)
		}
		out := extension.AgentToolResult{StructuredContent: result.Structured, IsError: result.IsError}
		if len(result.Details) > 0 {
			out.Details = result.Details
		}
		// Only a direct model call can finish a turn with engine-verified posts.
		if len(result.EndPosts) > 0 && !result.IsError && roots.root(id) == id {
			out.Details = pig.EndPost{EndPost: result.EndPosts[len(result.EndPosts)-1], EndPosts: result.EndPosts}
			out.Terminate = true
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
