package agent

import (
	"context"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/contract"
)

// This is the engine link, not a server advertised to the model.
func fixtureGitHubRead(t *testing.T, turn contract.TurnID) http.Handler {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "fixture"}, nil)
	type input struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "list_branches"}, func(_ context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		if in.Owner != "o" || in.Repo != "r" {
			t.Errorf("bad GitHub read: %+v", in)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fixture-branch"}}}, nil, nil
	})
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if r.URL.Path != contract.GitHubReadPath || r.Header.Get(contract.TurnHeader) != string(turn) {
			t.Errorf("wrong GitHub read scope: %s, %q", r.URL.Path, r.Header.Get(contract.TurnHeader))
		}
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true})
}
