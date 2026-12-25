package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/resident-labs/dyna/box/compute"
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
	MirrorSandbox() func() acp.Sandbox
}

// Each workflow turn gets its own native CLI, engine pin and listener. Its one
// MCP server serves exactly the agent's tool list. No general Dyna server.
type acpAgent struct {
	acpHarness
	id     contract.TurnID
	mu     sync.Mutex
	finish context.CancelFunc // cancels only the current prompt, not the workflow attempt
	result json.RawMessage
}

func (w conversationWorker) openACPAgent(client *Client, hello contract.RuntimeHello, home, cwd string) openBoundAgent {
	return func(ctx context.Context, turn contract.AgentTurn, dir, resume string, schema *jsonschema.Schema, toolCall func()) (_ agentSession, err error) {
		remote := compute.NewRemote(client.http)
		a := &acpAgent{id: contract.TurnID(turn.ID)}
		mux := http.NewServeMux()
		var github *http.Client
		if hello.GitHub {
			github = client.http
		}
		tools, posting := workflowTools(ctx, compute.Tools(remote, true, turn.Tools), turn, github, schema, remoteAgentPost(remote, turn.ID))
		sandbox := sandboxmcp.New(tools, a.turn)
		mux.Handle(agySandboxPath, sandbox)
		instructions := "Use only your configured MCP tools. The sandbox server grants: " + strings.Join(compute.Names(tools), ", ") + ". No native tools or subagents."
		if schema != nil {
			instructions += "\n" + schemaInstructions(turn.Schema)
		}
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
		activity := func(_ contract.TurnID, kind contract.ActivityKind, _ string) {
			if kind == contract.ActivityTool {
				toolCall()
			}
		}
		if hello.Harness == contract.HarnessVibe {
			cfg := w.vibeConfig(hello, home, cwd, dir, resume, servers)
			cfg.Instructions += "\n\n" + turn.Instructions
			cfg.Model, cfg.ModelInstructions = turn.Profile.Model, turn.Profile.ModelInstructions
			cfg.ToolInstructions, cfg.Activity, cfg.CancelTimeout = instructions, activity, agentSettle/2
			h, err := vibe.Prepare(cfg)
			if err == nil {
				a.acpHarness = h
				sandbox.Bind(a)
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
		} else {
			cfg := w.agyConfig(hello, home, cwd, dir, resume, servers)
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
			sandbox.Bind(a)
		}
		h := a.acpHarness
		// The shared agent loop adds recovery once to the first prompt.
		if err := h.Bind(ctx, contract.ConversationStart{Generation: hello.Generation}); err != nil {
			return nil, errors.Join(err, h.Close())
		}
		if err := h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextCwd, Text: cmp.Or(turn.Dir, hello.Workdir)}}); err != nil {
			return nil, errors.Join(err, h.Close())
		}
		return &providerAgentSession{posting.wrap(a), server}, nil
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

// MirrorSandbox ends the prompt on an accepted result, once the transcript has it.
func (a *acpAgent) MirrorSandbox() func() acp.Sandbox {
	capture := a.acpHarness.MirrorSandbox()
	return func() acp.Sandbox {
		sandbox := capture()
		finish := sandbox.Finish
		sandbox.Finish = func(req contract.ToolRequest, result contract.ToolResult) {
			finish(req, result)
			if req.Tool != resultTool || result.IsError {
				return
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.finish != nil && a.result == nil {
				a.result = result.Details
				a.finish()
			}
		}
		return sandbox
	}
}
