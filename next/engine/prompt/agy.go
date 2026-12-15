package prompt

import (
	"sync"

	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
)

// AgyTools lists the common session tools. The CLI's lazy declarations point
// to files outside compute. Leave optional tools such as Discord to the
// conversation's scoped tool_search, and never send this to workflow agents.
var AgyTools = sync.OnceValues(func() (string, error) {
	s, err := dynamcp.New(nil, nil, post.Preparer{})
	if err != nil {
		return "", err
	}
	return `# Tool calls

Use call_mcp_tool. For .../mcp/SERVER/TOOL.json get the schema with {"ServerName":"sandbox","ToolName":"tool_search","Arguments":{"server":"SERVER","tool":"TOOL"}} instead of reading a file.

On sandbox, run commands on a granted host with bash {"command":"...","host":"..."}. For a running job use job {"action":"output","job":"job_..."} or {"action":"stop","job":"job_..."}.

ServerName "dyna". Each line lists ToolName: action(accepted fields). Put action and named fields together in Arguments. Unmarked types are strings.
Start a child: {"ServerName":"dyna","ToolName":"session","Arguments":{"action":"start","name":"reviewer","profile":"...","brief":"..."}}
Message a session: {"ServerName":"dyna","ToolName":"post","Arguments":{"action":"send","mentions":["reviewer"],"text":"..."}}

` + s.ActionIndex(), nil
})
