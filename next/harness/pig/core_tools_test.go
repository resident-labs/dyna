package pig

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Reopening an existing legacy PiG transcript (which previously called tool_search and loaded
// mcp__dyna__session) in core-tools-only mode must strip all obsolete tool_addition/tool_removal
// schemas and top-level tools on BOTH uncompacted resume and post-compaction turns, while
// preserving conversation history cleanly in the same JSONL file.
func TestLegacyTranscriptReopenInCoreModeStripsStaleToolsBeforeAndAfterCompaction(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "dyna", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "session", Description: "Manage sessions"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "session-list"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)

	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		text := r.AllText()
		switch {
		case strings.Contains(text, "legacy turn") && !strings.Contains(text, "mcp__dyna__session") && !strings.Contains(text, "after-cutover"):
			return []pigtest.Block{{Tool: "tool_search", Input: `{"query":"session"}`}}
		case strings.Contains(text, "after-compact"):
			return []pigtest.Block{{Text: "compacted-core-ok"}}
		case strings.Contains(text, "after-cutover"):
			return []pigtest.Block{{Text: "uncompacted-core-ok"}}
		default:
			return []pigtest.Block{{Text: "legacy-done"}}
		}
	}

	baseCfg := config(t, model, "")
	if err := os.WriteFile(filepath.Join(baseCfg.AgentDir, "mcp.json"), []byte(`{"mcpServers":{"dyna":{"url":"`+ts.URL+`","exposure":"deferred"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Legacy turn loads mcp__dyna__session via tool_search and writes it into the JSONL transcript.
	legacyCfg := baseCfg
	legacyCfg.Bare = true
	legacyCfg.MCPDir = baseCfg.AgentDir
	legacyCfg.Tools = []string{"read", "write", "edit", "bash", "tool_search"}
	legacy, err := Open(context.Background(), legacyCfg)
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	start(t, legacy, "legacy turn: remember secret-marker-42 "+strings.Repeat("word ", 20000))
	start(t, legacy, "second legacy turn "+strings.Repeat("more ", 20000))
	sessionFile := legacy.SessionFile()
	if !slices.Contains(legacy.session.ActiveToolNames(), "mcp__dyna__session") {
		t.Fatalf("legacy session did not load mcp__dyna__session: %v", legacy.session.ActiveToolNames())
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy: %v", err)
	}

	// 2. Reopen the EXACT same JSONL file in core-tools-only mode (removing stale mcp.json).
	_ = os.Remove(filepath.Join(baseCfg.AgentDir, "mcp.json"))
	coreCfg := baseCfg
	coreCfg.New = false
	coreCfg.Resume = sessionFile
	coreCfg.Bare = true
	coreCfg.CoreTools = true
	coreCfg.MCPDir = ""
	coreCfg.Tools = []string{"read", "write", "edit", "bash"}
	core, err := Open(context.Background(), coreCfg)
	if err != nil {
		t.Fatalf("open core: %v", err)
	}
	t.Cleanup(func() { _ = core.Close() })
	if core.SessionFile() != sessionFile {
		t.Fatalf("reopened wrong session file: got %s want %s", core.SessionFile(), sessionFile)
	}

	beforeCount := len(model.Requests())
	start(t, core, "after-cutover turn")
	reqs := model.Requests()[beforeCount:]
	if len(reqs) == 0 {
		t.Fatal("no model request sent on uncompacted core reopen")
	}
	assertCoreOnlyWireRequest(t, "uncompacted reopen", reqs[0], []string{"read", "write", "edit", "bash"})
	if !strings.Contains(reqs[0].AllText(), "secret-marker-42") {
		t.Fatalf("uncompacted reopen lost conversation context: %s", reqs[0].AllText())
	}

	// 3. Compact and send another turn; top-level tools must still be strictly core-only.
	if result, err := core.Compact(context.Background(), 0); err != nil || !result.Compacted {
		t.Fatalf("compact: result=%+v err=%v", result, err)
	}
	afterCompactCount := len(model.Requests())
	start(t, core, "after-compact turn")
	compactReqs := model.Requests()[afterCompactCount:]
	if len(compactReqs) == 0 {
		t.Fatal("no model request sent after compaction")
	}
	assertCoreOnlyWireRequest(t, "compacted reopen", compactReqs[0], []string{"read", "write", "edit", "bash"})
}

func assertCoreOnlyWireRequest(t *testing.T, label string, req pigtest.Request, wantTools []string) {
	t.Helper()
	var got []string
	for _, rawTool := range req.Tools {
		var tool struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rawTool, &tool); err != nil {
			t.Fatalf("%s: decode tool: %v", label, err)
		}
		got = append(got, tool.Name)
	}
	slices.Sort(got)
	want := slices.Clone(wantTools)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s: top-level tools = %v, want %v", label, got, want)
	}
	msgsBlob, _ := json.Marshal(req.Messages)
	toolsBlob, _ := json.Marshal(req.Tools)
	for _, forbidden := range []string{`"tool_addition"`, `"tool_removal"`, `"tool_definition"`} {
		if strings.Contains(string(msgsBlob), forbidden) {
			t.Fatalf("%s: messages still contain %s:\n%s", label, forbidden, msgsBlob)
		}
	}
	for _, forbidden := range []string{`"name":"tool_search"`, `"name":"codemode"`, `"name":"mcp__dyna__session"`} {
		if strings.Contains(string(toolsBlob), forbidden) {
			t.Fatalf("%s: top-level tools still contain %s:\n%s", label, forbidden, toolsBlob)
		}
	}
	_ = contract.CoreTools
}
