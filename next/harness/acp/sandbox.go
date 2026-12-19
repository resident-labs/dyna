package acp

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// Sandbox is captured before reading an MCP request body, so even a delayed
// request belongs to the prompt that issued it. Start refuses a stale prompt.
// The CLI doesn't forward its ACP call ID to MCP. Mirror the executor's call
// and result together, never by guessing which ACP notification corresponds
// to a path or a receipt.
type Sandbox struct {
	Start     func(contract.ToolRequest) bool
	Finish    func(contract.ToolRequest, contract.ToolResult)
	SendImage func(context.Context, string, string) (string, error) // native steer instead of an MCP image
	Vision    func() bool                                           // check the selected model before returning an MCP image
}
