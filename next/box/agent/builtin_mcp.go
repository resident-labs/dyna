package agent

import (
	"encoding/json"

	"github.com/resident-labs/dyna/box/mcpfs"
)

const (
	// BuiltinMCPServer is the reserved server namespace Dyna publishes on /box/mcp for built-in tools.
	BuiltinMCPServer = "dyna"
	// BuiltinWebSearchTool is Dyna's built-in web search tool at /box/mcp/dyna/tools/web_search.
	BuiltinWebSearchTool = "web_search"
)

var builtinWebSearchSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["query"],"properties":{"query":{"type":"string","description":"Search query"},"limit":{"type":"integer","description":"Maximum results (1 to 10; default 5)","minimum":1,"maximum":10}}}`)

// BuiltinMCPServerCatalog returns Dyna's built-in server published alongside shared and authorized room MCP servers.
func BuiltinMCPServerCatalog() mcpfs.Server {
	return mcpfs.Server{
		Name: BuiltinMCPServer,
		Tools: []mcpfs.Tool{{
			Name:        BuiltinWebSearchTool,
			Description: "Run a web search for query. Limit is 1 to 10 results; omit it for 5. An empty provider means all providers failed; a named provider can return zero results. Whatever you report from a search names its sources by URL, with what each one said.",
			InputSchema: builtinWebSearchSchema,
		}},
	}
}
