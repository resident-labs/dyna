package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

// Antigravity adds toolSummary to the arguments of a call, which every tool of a workflow agent accepts.
func TestAWorkflowAgentsToolsAcceptAToolSummary(t *testing.T) {
	schema, err := compileSchema([]byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]string{}
	record := func(tool compute.Tool) compute.Tool {
		run := tool.Run
		tool.Run = func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
			ran[tool.Name] = string(req.Args)
			if tool.Name != resultTool {
				return contract.ToolResult{}
			}
			return run(ctx, req)
		}
		return tool
	}
	tools := []compute.Tool{
		record(structuredOutput(schema)),
		record((&postingAgent{}).postTool(t.Context(), nil)),
		record(githubRead(http.DefaultClient, contract.AgentTurn{ID: "a"})),
	}
	server := sandboxmcp.New(tools, func() contract.TurnID { return "turn_1" })
	for name, args := range map[string]string{
		resultTool:    `{"result":{"ok":true},"toolSummary":"s"}`,
		"post":        `{"text":"hi","toolSummary":"s"}`,
		"github_read": `{"tool":"list_branches","toolSummary":"s"}`,
	} {
		answer := httptest.NewRecorder()
		server.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)))
		if ran[name] == "" || strings.Contains(answer.Body.String(), `"isError":true`) {
			t.Errorf("%s: %s", name, answer.Body)
		}
	}
}
