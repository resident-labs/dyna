package compute

import (
	"github.com/resident-labs/dyna/contract"
	"strings"
	"testing"
)

func TestNoWorkspaceCanCallOldModelTools(t *testing.T) {
	s, answers, _ := newServer(t)
	for _, tool := range []string{"mcp__dyna__post", "mcp__dyna__goal", "tool_search", "codemode"} {
		for id, granted := range map[string][]string{"session": nil, "reader": contract.AgentReadOnlyTools, "writer": contract.AgentTools} {
			req := computeTool(id+tool, id, tool, tool, map[string]any{})
			if granted != nil {
				req.Scope = contract.ToolScope{Worker: true, Agent: contract.AgentID(id), Tools: granted}
			}
			s.Handle(t.Context(), req)
			if answer := answers.wait(t, req.ID); answer.Tool == nil || !strings.HasPrefix(answer.Tool.Error, "Unknown tool") {
				t.Fatalf("%s got %s: %+v", id, tool, answer.Tool)
			}
		}
	}
}
