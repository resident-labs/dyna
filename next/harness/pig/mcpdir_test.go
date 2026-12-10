package pig

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// A bare session with an MCP folder finds the folder's deferred tools with tool_search and calls them, while its tool list
// stays exact otherwise.
func TestABareSessionUsesTheServersOfItsMCPFolder(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "get_me", Description: "Who the GitHub token belongs to."}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "octocat"}}}, nil, nil
	})
	github := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(github.Close)
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "mcp.json"), []byte(`{"mcpServers":{"github":{"url":"`+github.URL+`","exposure":"deferred"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		switch text := r.AllText(); {
		case strings.Contains(text, "octocat"):
			return []pigtest.Block{{Text: "done"}}
		case strings.Contains(text, "mcp__github__get_me") && strings.Contains(text, "toolu_"):
			return []pigtest.Block{{Tool: "mcp__github__get_me", Input: `{}`}}
		}
		return []pigtest.Block{{Tool: "tool_search", Input: `{"query":"get_me"}`}}
	}
	c := config(t, model, "")
	c.Bare, c.MCPDir, c.Tools = true, folder, []string{"read", "tool_search"}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	start(t, h, "Who am I on GitHub?")
	requests := model.Requests()
	last := requests[len(requests)-1]
	if !strings.Contains(last.AllText(), "octocat") {
		t.Fatalf("the last request: %s", last.AllText())
	}
	if tools := h.session.ActiveToolNames(); !strings.Contains(strings.Join(tools, ","), "mcp__github__get_me") || strings.Contains(strings.Join(tools, ","), "bash") {
		t.Fatalf("tools %v", tools)
	}
}
