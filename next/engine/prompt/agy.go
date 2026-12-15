package prompt

import (
	"encoding/json"
	"regexp"
	"sync"

	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
)

var agyRegistry = sync.OnceValues(func() (*dynamcp.Server, error) {
	return dynamcp.New(nil, nil, post.Preparer{})
})

// AgyTools lists the common session tools. The CLI's lazy declarations point
// to files outside compute. Leave optional tools such as Discord to the
// conversation's scoped tool_search, and never send this to workflow agents.
var AgyTools = sync.OnceValues(func() (string, error) {
	s, err := agyRegistry()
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

var agySchema = regexp.MustCompile(`^/tmp/conversation-[0-9]+/agy/antigravity-acp/mcp/dyna/([a-z_]+)\.json$`)

// AgySchemaHint answers a failed read of a runtime-only Dyna schema. Native
// compaction can advertise these paths before the next prompt restores AgyTools.
func AgySchemaHint(args json.RawMessage, failure string) string {
	var req struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &req) != nil || failure != "ENOENT: no such file or directory, access '"+req.Path+"'" {
		return ""
	}
	match := agySchema.FindStringSubmatch(req.Path)
	if match == nil {
		return ""
	}
	s, err := agyRegistry()
	if err != nil {
		return ""
	}
	shapes := s.ActionSignatures(match[1])
	if shapes == "" {
		return ""
	}
	return "This schema is outside the workspace. Dyna actions and named fields:\n" + shapes + "\n" +
		`For details use call_mcp_tool {"ServerName":"dyna","ToolName":"` + match[1] + `","Arguments":{"action":"help"}}`
}
