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

// Load a deferred tool without ever calling it. The first request after an
// exact reopen must declare the current schema before any call can auto-load it.
func TestCompactedSearchRestoresOnlyCurrentMCPTools(t *testing.T) {
	const name = "mcp__docs__lookup"
	for _, tc := range []struct{ mode, want string }{
		{"same", "original lookup"}, {"changed", "updated lookup"}, {"revoked", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			done := []pigtest.Block{{Text: "done"}}
			model := pigtest.NewModel(
				[]pigtest.Block{{Tool: "tool_search", Input: `{"query":"lookup","limit":1}`}}, done, done,
				[]pigtest.Block{{Text: "summary"}},
				[]pigtest.Block{{Tool: name, Input: `{}`}}, done,
			)
			c := config(t, model, "")
			c.Bare, c.SkipBuiltinTools, c.MCPDir = true, true, c.AgentDir
			configure := func(description string) {
				t.Helper()
				servers := "{}"
				if description != "" {
					server := mcp.NewServer(&mcp.Implementation{Name: "docs", Version: "1"}, nil)
					mcp.AddTool(server, &mcp.Tool{Name: "lookup", Description: description}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
						return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "executed " + description}}}, nil, nil
					})
					httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
					t.Cleanup(httpServer.Close)
					servers = `{"docs":{"url":"` + httpServer.URL + `","exposure":"deferred"}}`
				}
				if err := os.WriteFile(filepath.Join(c.AgentDir, "mcp.json"), []byte(`{"mcpServers":`+servers+`}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			configure("original lookup")
			h, err := Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			start(t, h, "load it "+strings.Repeat("word ", 20000))
			start(t, h, "more "+strings.Repeat("more ", 20000))
			if result, err := h.Compact(t.Context(), 0); err != nil || !result.Compacted {
				t.Fatalf("compaction %+v: %v", result, err)
			}
			if !strings.Contains(model.Requests()[1].AllText(), "Loaded 1 tool") {
				t.Fatal("tool_search did not load lookup")
			}
			c.Resume = h.SessionFile()
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			configure(tc.want)
			h, err = Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			before := len(model.Requests())
			start(t, h, "call it")
			requests := model.Requests()[before:]
			if len(requests) != 2 {
				t.Fatalf("got %d requests", len(requests))
			}
			var schema string
			for _, tool := range requests[0].Tools {
				if strings.Contains(string(tool), name) {
					schema = string(tool)
				}
			}
			result := string(requests[1].Messages[len(requests[1].Messages)-1])
			if tc.want == "" {
				if schema != "" || !strings.Contains(result, `"is_error":true`) || strings.Contains(result, "executed") {
					t.Fatalf("revoked tool: %s %s", schema, result)
				}
			} else if !strings.Contains(schema, tc.want) || !strings.Contains(result, "executed "+tc.want) {
				t.Fatalf("schema %s, result %.400s", schema, result)
			}
		})
	}
}
