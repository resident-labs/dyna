package pig

import (
	"encoding/json"
	"encoding/json/jsontext"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// MCPToolName matches PiG's workspace tools and qualified MCP names.
func MCPToolName(server, tool string) string {
	if server == "sandbox" {
		return tool
	}
	return "mcp__" + server + "__" + tool
}

// ToolCallBlock and ToolResultMessage are the Pi session format for tools in
// an ACP mirror. PiG writes this pair natively. Keep the same content and
// details as PiG's workspace extension, without the separate codemode payload.
func ToolCallBlock(id, name string, args json.RawMessage) map[string]any {
	return map[string]any{"type": "toolCall", "id": id, "name": name, "arguments": json.RawMessage(harness.MaskJSON(jsontext.Value(args)))}
}

func ToolResultMessage(id, name string, result contract.ToolResult) map[string]any {
	blocks := slices.Clone(result.Content)
	for i := range blocks {
		blocks[i].Text = harness.Mask(blocks[i].Text)
	}
	msg := map[string]any{"role": "toolResult", "toolCallId": id, "toolName": name, "isError": result.IsError, "content": blocks}
	if len(result.Details) > 0 {
		msg["details"] = json.RawMessage(harness.MaskJSON(jsontext.Value(result.Details)))
	}
	return msg
}
