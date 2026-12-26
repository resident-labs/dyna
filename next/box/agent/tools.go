package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// sessionTools is every tool a session gets, in PiG, Antigravity and Vibe alike. A new session tool is one entry here.
func sessionTools(workspace compute.Dispatcher, client *Client, codemode bool) []compute.Tool {
	tools := compute.Tools(workspace, false, nil)
	if codemode {
		tools = append(slices.DeleteFunc(tools, func(t compute.Tool) bool { return t.Name == "bash" || t.Name == "job" }), execTool(workspace, sessionExecDescription))
	}
	return append(tools, todoTool(client.TodoSet))
}

// retryMissingReads wraps only PiG's top-level MCP read, not a script's
// nested reads. A script waiting on its own reads could never finish.
func retryMissingReads(tools []compute.Tool) *pig.ReadBatch {
	for i, tool := range tools {
		if tool.Name != "read" {
			continue
		}
		batch := new(pig.ReadBatch)
		tools[i].Run = func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
			// Snapshot before dispatch: a writer can finish while the first
			// answer is still on its way back from compute.
			done := batch.Siblings(req.Call)
			result := tool.Run(ctx, req)
			if done == nil || !result.IsError || len(result.Content) == 0 || !strings.HasPrefix(result.Content[0].Text, "ENOENT:") {
				return result
			}
			select {
			case <-ctx.Done():
			case <-done:
			}
			if ctx.Err() != nil {
				return contract.ToolResult{Error: ctx.Err().Error()}
			}
			// Keep the model's root ID but don't replay compute's cached miss.
			req.Call = "read_" + rand.Text()
			return tool.Run(ctx, req)
		}
		return batch
	}
	return nil
}

// agentWorkspace is a workflow agent's workspace grant, with exec in place of bash when its turn has it.
func agentWorkspace(d compute.Dispatcher, turn contract.AgentTurn) []compute.Tool {
	tools := compute.Tools(d, true, turn.Tools)
	if turn.Exec() {
		tools[slices.Index(turn.Tools, "bash")] = execTool(d, agentExecDescription)
	}
	return tools
}

// agentInstructions is a workflow agent's prompt: core, which every agent shares and which names the tools it has, then its own.
func agentInstructions(core string, turn contract.AgentTurn) string {
	if turn.Exec() {
		core = contract.ExecAgentPrompt(core)
	}
	return core + "\n\n" + turn.Instructions
}

// workflowTools is every tool a workflow agent gets, in PiG, Antigravity and Vibe alike: its workspace grant, then what its
// turn adds. The posting agent is nil unless the turn can post, and wraps the agent's session once that is open.
func workflowTools(ctx context.Context, workspace []compute.Tool, turn contract.AgentTurn, github *http.Client, schema *jsonschema.Schema, post sendAgentPost) ([]compute.Tool, *postingAgent) {
	tools := slices.Clone(workspace)
	if github != nil && slices.Equal(turn.Tools, contract.AgentReadOnlyTools) {
		tools = append(tools, githubRead(github, turn))
	}
	if schema != nil {
		tools = append(tools, structuredOutput(schema))
	}
	if !turn.Post {
		return tools, nil
	}
	posting := &postingAgent{next: make(chan struct{})}
	return append(tools, posting.postTool(ctx, post)), posting
}

func textContent(text string) []contract.ToolContent {
	return []contract.ToolContent{{Type: "text", Text: text}}
}

type sendAgentPost func(context.Context, string, string, []string) error

// A blocked worker can keep its turn open for a steer. PiG still delivers the text, once, as ordinary input.
type postingAgent struct {
	agentSession
	mu   sync.Mutex
	next chan struct{}
}

func (a *postingAgent) Steer(ctx context.Context, input contract.TurnInput) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.agentSession.Steer(ctx, input); err != nil {
		return err
	}
	close(a.next)
	a.next = make(chan struct{})
	return nil
}

// wrap is session with its steers seen by the post tool; an agent without one keeps session as it is.
func (a *postingAgent) wrap(session agentSession) agentSession {
	if a == nil {
		return session
	}
	a.agentSession = session
	return a
}

// postTool is an agent's post tool: text and files, to its parent only, so it has no recipient.
func (a *postingAgent) postTool(turn context.Context, send sendAgentPost) compute.Tool {
	return compute.Tool{ToolDefinition: extension.ToolDefinition{
		Name:          "post",
		Label:         "post",
		Description:   "Wake your parent with text and optional individual file paths. Your final answer goes to the script. If blocked on a decision, call post alone with waitForSteer: true to wait up to two minutes for the next steer, including a broadcast. Otherwise post returns immediately.",
		PromptSnippet: "Post to your parent",
		Parameters:    json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"waitForSteer":{"type":"boolean"}},"required":["text"]}`),
	}, Run: func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		var input struct {
			Text         string   `json:"text"`
			Paths        []string `json:"paths"`
			WaitForSteer bool     `json:"waitForSteer"`
		}
		if err := json.Unmarshal(req.Args, &input); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		if input.Text == "" && len(input.Paths) == 0 {
			return contract.ToolResult{Error: "give text or paths"}
		}
		var next <-chan struct{}
		if input.WaitForSteer {
			// A fast reply can arrive before the post call returns.
			a.mu.Lock()
			next = a.next
			a.mu.Unlock()
			input.Text = "Waiting up to two minutes for a steer.\n\n" + input.Text
		}
		if err := send(ctx, req.Call, input.Text, input.Paths); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		result := "Posted."
		if next != nil {
			select {
			case <-next:
				result = "Posted. A steer is queued; read it before continuing."
			case <-time.After(2 * time.Minute):
				result = "Posted. No steer in two minutes. This is not approval; report the blocker if you cannot proceed."
			case <-turn.Done():
				return contract.ToolResult{Error: turn.Err().Error()}
			case <-ctx.Done():
				return contract.ToolResult{Error: ctx.Err().Error()}
			}
		}
		return contract.ToolResult{Content: textContent(result)}
	}}
}
