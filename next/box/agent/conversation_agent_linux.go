package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/vibe"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type acpHarness interface {
	agentSession
	conversations
	SetPromptSections(context.Context, []contract.ContextSection) error
	StateLost() bool
}

// Each workflow turn gets its own native CLI, engine pin and
// listener. Only the engine-approved workspace tools and, where granted,
// parent post and structured output are registered. No general Dyna server.
type acpAgent struct {
	acpHarness
	remote compute.Dispatcher
	id     contract.TurnID
	mu     sync.Mutex
	finish context.CancelFunc // cancels only the current prompt, not the workflow attempt
	result json.RawMessage
}

func (w conversationWorker) openACPAgent(client *Client, hello contract.RuntimeHello, home, cwd string) openBoundAgent {
	coreMode := hello.ToolMode == contract.ToolModeCore
	return func(ctx context.Context, turn contract.AgentTurn, dir, resume string, schema *jsonschema.Schema, toolCall func()) (_ agentSession, err error) {
		remote := compute.NewRemote(client.http)
		a := &acpAgent{remote: remote, id: contract.TurnID(turn.ID)}
		mux := http.NewServeMux()
		sandbox := sandboxmcp.New(a, a.turn, turn.Tools)
		mux.Handle(agySandboxPath, sandbox)
		var session agentSession = a
		var tools []extension.ToolDefinition
		instructions := "Use only your configured MCP tools. The sandbox server grants: " + strings.Join(turn.Tools, ", ") + ". No native tools or subagents."
		if turn.Post {
			posting := &postingAgent{agentSession: a, next: make(chan struct{})}
			session = posting
			tools = append(tools, posting.postTool(ctx, remoteAgentPost(remote, turn.ID)))
			instructions += " dyna.post sends a message only to your parent."
		}
		if schema != nil {
			output := structuredOutput(schema)
			output.Name = "structured_output"
			tools = append(tools, *output)
			instructions += "\n" + strings.Replace(schemaInstructions(turn.Schema), pigResultTool, acpResultTool, 1)
		}
		var declarations []sandboxmcp.Tool
		for _, tool := range tools {
			declarations = append(declarations, sandboxmcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters})
		}
		if len(tools) > 0 {
			mux.Handle(agyDynaPath, a.roleTools(tools, declarations))
		}
		// Preserve pre-cutover read-only GitHub MCP access for bash-less workflow agents
		// until the follow-up PR replaces it with a single narrow github_read tool.
		noBashGitHub := coreMode && hello.GitHub && !slices.Contains(turn.Tools, "bash")
		agentHello := hello
		if noBashGitHub {
			agentHello.MCP = nil
		}
		if (!coreMode || noBashGitHub) && hello.Harness == contract.HarnessAgy {
			discovery := newToolDiscovery(client.http, agentHello, sandbox, a.turn, contract.GitHubReadPath)
			if len(declarations) > 0 {
				discovery.local["dyna"] = declarations
			}
		}
		if !coreMode || noBashGitHub {
			grantMCP(mux, client, agentHello, contract.GitHubReadPath)
		}
		// Discovery may run before Start, but without a turn pin the engine
		// rejects calls to GitHub or an add-on, including after a result.
		server, err := serveScoped(ctx, func() (contract.TurnID, string) { return a.turn(), "" }, mux)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				server.Close()
			}
		}()
		servers := []acp.MCPServer{{Name: "sandbox", URL: server.URL + agySandboxPath, Headers: server.Headers}}
		if len(tools) > 0 {
			servers = append(servers, acp.MCPServer{Name: "dyna", URL: server.URL + agyDynaPath, Headers: server.Headers})
		}
		if !coreMode || noBashGitHub {
			servers = append(servers, server.acpMCP(agentHello, contract.GitHubReadPath)...)
		}
		activity := func(_ contract.TurnID, kind contract.ActivityKind, _ string) {
			if kind == contract.ActivityTool {
				toolCall()
			}
		}
		if hello.Harness == contract.HarnessVibe {
			cfg := w.vibeConfig(hello, home, cwd, dir, resume, servers)
			cfg.CoreTools = coreMode && !noBashGitHub
			cfg.Instructions += "\n\n" + turn.Instructions
			cfg.Model, cfg.ModelInstructions = turn.Profile.Model, turn.Profile.ModelInstructions
			cfg.ToolInstructions, cfg.Activity, cfg.CancelTimeout = instructions, activity, agentSettle/2
			h, err := vibe.Prepare(cfg)
			if err == nil {
				sandbox.BindImageCheck(h.Vision)
				err = h.Connect(ctx)
			}
			if err == vibe.ErrSetup {
				return nil, errAgentSetup
			}
			if err == vibe.ErrStateLost {
				return nil, provider.ErrStateLost
			}
			if err != nil {
				return nil, err
			}
			a.acpHarness = h
		} else {
			cfg := w.agyConfig(hello, home, cwd, dir, resume, servers)
			cfg.CoreTools = coreMode && !noBashGitHub
			if coreMode && !noBashGitHub {
				cfg.GitHub = false
			}
			cfg.Instructions += "\n\n" + turn.Instructions
			cfg.Model, cfg.ModelInstructions = turn.Profile.Model, turn.Profile.ModelInstructions
			cfg.ToolInstructions = instructions
			cfg.CollectClosingTexts = schema != nil
			cfg.CancelTimeout = agentSettle
			h, err := agy.Open(ctx, cfg)
			if err == agy.ErrStateLost {
				return nil, provider.ErrStateLost
			}
			if err != nil {
				return nil, err
			}
			h.Activity = activity
			a.acpHarness = h
			sandbox.BindAgy(h)
		}
		h := a.acpHarness
		// The shared agent loop adds recovery once to the first prompt.
		if err := h.Bind(ctx, contract.ConversationStart{Generation: hello.Generation}); err != nil {
			return nil, errors.Join(err, h.Close())
		}
		if err := h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextCwd, Text: cmp.Or(turn.Dir, hello.Workdir)}}); err != nil {
			return nil, errors.Join(err, h.Close())
		}
		return &providerAgentSession{session, server}, nil
	}
}

// Only the native harness knows whether the CLI was lost mid-prompt.
// An ordinary failed model reply still leaves a reusable conversation.
func (a *acpAgent) Close() error {
	err := a.acpHarness.Close()
	if err == nil && a.StateLost() {
		return provider.ErrStateLost
	}
	return err
}

func (a *acpAgent) Start(ctx context.Context, _ contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	// Cancel only this prompt on acceptance. Start joins the ACP cancel
	// handshake (or kills the CLI after CancelTimeout) before returning.
	// The outer workflow context still owns a real stop or deadline.
	prompt, finish := context.WithCancel(ctx)
	defer finish()
	a.mu.Lock()
	a.finish = finish
	a.mu.Unlock()
	ended, err := a.acpHarness.Start(prompt, a.id, inputs, started)
	a.mu.Lock()
	a.finish = nil
	ended.ToolResult = a.result
	a.mu.Unlock()
	if ended.ToolResult != nil && errors.Is(err, context.Canceled) {
		ended.Outcome, err = contract.TurnCompleted, nil
	}
	return ended, err
}

func (a *acpAgent) turn() contract.TurnID {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finish == nil || a.result != nil {
		return ""
	}
	return a.id
}

func (a *acpAgent) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	if req.Turn == "" {
		return contract.ToolResult{Error: "this agent turn is not accepting calls"}
	}
	return a.remote.Call(ctx, req)
}

// Use the same post and schema implementations as PiG. This endpoint is not
// a session MCP proxy: a method not explicitly registered cannot run.
func (a *acpAgent) roleTools(tools []extension.ToolDefinition, list []sandboxmcp.Tool) http.Handler {
	var transport mcphttp.Transport
	endpoint := mcphttp.Endpoint{Name: "dyna", Version: "1", Tools: list, ParseCall: func(params json.RawMessage) (func(context.Context) mcphttp.Result, bool) {
		var call struct {
			Name      string
			Arguments json.RawMessage
		}
		if json.Unmarshal(params, &call) != nil {
			return nil, false
		}
		for _, tool := range tools {
			if tool.Name != call.Name {
				continue
			}
			return func(ctx context.Context) mcphttp.Result {
				fail := func(err error) mcphttp.Result {
					return mcphttp.Result{IsError: true, Content: []mcphttp.Content{{Type: "text", Text: err.Error()}}}
				}
				if a.turn() == "" {
					return fail(errors.New("this agent turn is not accepting calls"))
				}
				result, err := tool.Execute(ctx, "mcp_"+rand.Text(), call.Arguments, nil)
				if err != nil {
					return fail(err)
				}
				if tool.Name == "structured_output" {
					a.mu.Lock()
					if a.finish == nil || a.result != nil {
						a.mu.Unlock()
						return fail(errors.New("this agent turn is not accepting calls"))
					}
					a.result = result.Details.(json.RawMessage)
					a.finish()
					a.mu.Unlock()
				}
				var content []mcphttp.Content
				for _, part := range result.Content {
					content = append(content, mcphttp.Content{Type: "text", Text: part.(ai.TextContent).Text})
				}
				return mcphttp.Result{Content: content}
			}, true
		}
		return nil, false
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { transport.Serve(w, r, endpoint) })
}

func grantMCP(mux *http.ServeMux, client *Client, hello contract.RuntimeHello, githubPath string) {
	if len(hello.MCP) > 0 {
		mux.Handle(contract.RuntimeMCPPath, roomMCPRoute(client.http.Transport))
	}
	if hello.GitHub && !slices.Contains(hello.MCP, "github") {
		mux.Handle(githubPath, modelRoute(client.http.Transport))
	}
}
