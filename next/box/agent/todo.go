package agent

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
)

// todoTool replaces the agent's list of steps. The engine checks the list, and its refusal says what to change.
func todoTool(set func(context.Context, contract.TodoSetRequest) (contract.TodoSetResponse, error)) compute.Tool {
	return compute.Tool{ToolDefinition: extension.ToolDefinition{
		Name:          "todo",
		Label:         "todo",
		PromptSnippet: "Keep a list of your steps",
		Description:   "Keeps your list of steps. The user reads it, so each step must make sense to them without knowing the work. Send the whole list each time, because it replaces the old one. An empty list clears it.\n- A step is open, doing, done or waiting. For a waiting step, say in `for` what it waits for, such as a CI run. A decision you need from the user is a question: ask it with `dyna question ask`, then wait for exactly `@user`, which is refused unless your own question is open. An optional idea is not a step.\n- At most 12 steps of up to 50 words.\n- If you stop with open steps and nothing is running that will wake you, you're reminded once.",
		Parameters:    json.RawMessage(`{"type":"object","properties":{"steps":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"state":{"type":"string","enum":["open","doing","done","waiting"]},"for":{"type":"string","description":"What a waiting step waits for; exactly @user for your open question to the user"}},"required":["text","state"]}}},"required":["steps"]}`),
	}, Run: func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		var list contract.TodoSetRequest
		if err := json.Unmarshal(req.Args, &list); err != nil {
			return contract.ToolResult{Error: err.Error()}
		}
		if _, err := set(ctx, list); err != nil {
			var refused apiError
			if errors.As(err, &refused) && refused.message != "" {
				return contract.ToolResult{Error: refused.message}
			}
			return contract.ToolResult{Error: err.Error()}
		}
		return contract.ToolResult{Content: textContent("Saved your list.")}
	}}
}
