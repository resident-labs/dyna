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
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Reopening an existing legacy PiG transcript (with SupportsMidConvoToolChanges=true,
// legacy "Boxes have no gh" preamble, deferred_tools catalog, and tool_search/mcp__dyna__*)
// in core-tools-only mode must strip __pi_deferred_placeholder__, obsolete tool schemas,
// deferred_tools, and stale legacy active instructions on BOTH uncompacted (req 1 & 2) and
// compacted turns without mutating the shared transcript.
func TestLegacyTranscriptReopenInCoreModeStripsStaleToolsAndPromptBeforeAndAfterCompaction(t *testing.T) {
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
		case strings.Contains(text, "after-cutover-2"):
			return []pigtest.Block{{Text: "uncompacted-core-2-ok"}}
		case strings.Contains(text, "after-cutover"):
			return []pigtest.Block{{Text: "uncompacted-core-ok"}}
		default:
			return []pigtest.Block{{Text: "legacy-done"}}
		}
	}

	legacyPreamble := "Boxes have no gh. Use mcp__github__ and tool_search and mcp__dyna__session."
	corePreamble := "Core mode: use gh -R owner/repo, dyna CLI, and /box/mcp."

	baseCfg := config(t, model, legacyPreamble)
	// Use tools-model which enables supportsMidConvoSystemMessages + supportsMidConvoToolChanges.
	baseCfg.Model = contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "tools-model"}
	if err := os.WriteFile(filepath.Join(baseCfg.AgentDir, "mcp.json"), []byte(`{"mcpServers":{"dyna":{"url":"`+ts.URL+`","exposure":"deferred"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Legacy turn loads mcp__dyna__session via tool_search and writes legacy head + deferred_tools into JSONL.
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
	coreCfg.Instructions = corePreamble
	coreCfg.Tools = []string{"read", "write", "edit", "bash"}
	core, err := Open(context.Background(), coreCfg)
	if err != nil {
		t.Fatalf("open core: %v", err)
	}
	t.Cleanup(func() { _ = core.Close() })
	if core.SessionFile() != sessionFile {
		t.Fatalf("reopened wrong session file: got %s want %s", core.SessionFile(), sessionFile)
	}
	if err := core.SetPromptSections(context.Background(), []contract.ContextSection{
		{Key: contract.ContextPreamble, Text: corePreamble},
	}); err != nil {
		t.Fatalf("SetPromptSections: %v", err)
	}

	// Request 1 (uncompacted reopen) and Request 2 (second uncompacted turn).
	for _, tc := range []struct {
		label  string
		prompt string
	}{
		{"uncompacted reopen req 1", "after-cutover turn"},
		{"uncompacted reopen req 2", "after-cutover-2 turn"},
	} {
		before := len(model.Requests())
		start(t, core, tc.prompt)
		reqs := model.Requests()[before:]
		if len(reqs) == 0 {
			t.Fatalf("%s: no model request sent", tc.label)
		}
		assertCoreOnlyWireRequest(t, tc.label, reqs[0], []string{"read", "write", "edit", "bash"}, corePreamble)
		if !strings.Contains(reqs[0].AllText(), "secret-marker-42") {
			t.Fatalf("%s: lost conversation context", tc.label)
		}
	}

	// 3. Compact and send another turn; top-level tools and prompt must stay clean core-only.
	if result, err := core.Compact(context.Background(), 0); err != nil || !result.Compacted {
		t.Fatalf("compact: result=%+v err=%v", result, err)
	}
	afterCompactCount := len(model.Requests())
	start(t, core, "after-compact turn")
	compactReqs := model.Requests()[afterCompactCount:]
	if len(compactReqs) == 0 {
		t.Fatal("no model request sent after compaction")
	}
	assertCoreOnlyWireRequest(t, "compacted reopen", compactReqs[0], []string{"read", "write", "edit", "bash"}, corePreamble)
}

// Genuine two-park legacy -> core -> legacy transition on the same JSONL file must restore
// actual active registrations for mcp__dyna__post, mcp__dyna__goal, tool_search, and codemode
// so calls succeed (not "Tool mcp__dyna__post not found").
func TestPiGLegacyToCoreToLegacyRollbackRestoresActiveTools(t *testing.T) {
	var postCalls, goalCalls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "dyna", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "post", Description: "Post a message"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		postCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "post-sent"}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "goal", Description: "Manage goal"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		goalCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "goal-updated"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)

	var phase atomic.Int32
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		text := r.AllText()
		switch phase.Load() {
		case 1: // initial legacy: load & call post+goal
			if postCalls.Load() == 0 {
				return []pigtest.Block{{Tool: "mcp__dyna__post", Input: `{}`}}
			}
			if goalCalls.Load() == 0 {
				return []pigtest.Block{{Tool: "mcp__dyna__goal", Input: `{}`}}
			}
			return []pigtest.Block{{Text: "legacy-1-ok"}}
		case 2: // core turn (persists tool removals)
			return []pigtest.Block{{Text: "core-2-ok"}}
		case 3: // rollback legacy: MUST execute mcp__dyna__post AND mcp__dyna__goal cleanly
			if strings.Contains(text, "not found") {
				return []pigtest.Block{{Text: "ERROR-TOOL-NOT-FOUND"}}
			}
			if postCalls.Load() < 2 {
				return []pigtest.Block{{Tool: "mcp__dyna__post", Input: `{}`}}
			}
			if goalCalls.Load() < 2 {
				return []pigtest.Block{{Tool: "mcp__dyna__goal", Input: `{}`}}
			}
			return []pigtest.Block{{Text: "rollback-3-ok"}}
		default:
			return []pigtest.Block{{Text: "done"}}
		}
	}

	baseCfg := config(t, model, "legacy instructions")
	baseCfg.Model = contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "tools-model"}
	mcpJSON := []byte(`{"mcpServers":{"dyna":{"url":"` + ts.URL + `","exposure":"deferred","toolExposure":{"post":"direct","goal":"direct"}}}}`)
	mcpPath := filepath.Join(baseCfg.AgentDir, "mcp.json")

	// Phase 1: legacy session.
	if err := os.WriteFile(mcpPath, mcpJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	phase.Store(1)
	legacy1Cfg := baseCfg
	legacy1Cfg.Bare = true
	legacy1Cfg.SkipBuiltinTools = true
	legacy1Cfg.MCPDir = baseCfg.AgentDir
	legacy1Cfg.ToolModifiers = []string{"+codemode", "+bash", "+tool_search", "+mcp__dyna__post", "+mcp__dyna__goal"}
	legacy1, err := Open(context.Background(), legacy1Cfg)
	if err != nil {
		t.Fatalf("open legacy 1: %v", err)
	}
	start(t, legacy1, "phase 1 legacy")
	sessionFile := legacy1.SessionFile()
	if postCalls.Load() != 1 || goalCalls.Load() != 1 {
		t.Fatalf("phase 1 calls: post=%d goal=%d, want 1,1", postCalls.Load(), goalCalls.Load())
	}
	if err := legacy1.Close(); err != nil {
		t.Fatalf("close legacy 1: %v", err)
	}

	// Phase 2: park & reopen in core mode (persists removals of legacy tools).
	_ = os.Remove(mcpPath)
	phase.Store(2)
	coreCfg := baseCfg
	coreCfg.New = false
	coreCfg.Resume = sessionFile
	coreCfg.Bare = true
	coreCfg.SkipBuiltinTools = true
	coreCfg.CoreTools = true
	coreCfg.MCPDir = ""
	coreCfg.Tools = []string{"read", "write", "edit", "bash"}
	core, err := Open(context.Background(), coreCfg)
	if err != nil {
		t.Fatalf("open core 2: %v", err)
	}
	start(t, core, "phase 2 core")
	if err := core.Close(); err != nil {
		t.Fatalf("close core 2: %v", err)
	}

	// Phase 3: park & rollback to legacy mode with ToolModifiers (keeping len(Tools)==0 so codemode loads!).
	if err := os.WriteFile(mcpPath, mcpJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	phase.Store(3)
	rollbackCfg := baseCfg
	rollbackCfg.New = false
	rollbackCfg.Resume = sessionFile
	rollbackCfg.Bare = true
	rollbackCfg.SkipBuiltinTools = true
	rollbackCfg.MCPDir = baseCfg.AgentDir
	rollbackCfg.ToolModifiers = []string{"+codemode", "+bash", "+tool_search", "+mcp__dyna__post", "+mcp__dyna__goal"}
	rollback, err := Open(context.Background(), rollbackCfg)
	if err != nil {
		t.Fatalf("open rollback 3: %v", err)
	}
	t.Cleanup(func() { _ = rollback.Close() })
	ended := start(t, rollback, "phase 3 rollback")
	if ended.Final != "rollback-3-ok" {
		t.Fatalf("rollback final = %q, want rollback-3-ok", ended.Final)
	}
	if postCalls.Load() != 2 || goalCalls.Load() != 2 {
		t.Fatalf("rollback calls: post=%d goal=%d, want 2,2", postCalls.Load(), goalCalls.Load())
	}
	active := rollback.session.ActiveToolNames()
	for _, want := range []string{"codemode", "tool_search", "mcp__dyna__post", "mcp__dyna__goal"} {
		if !slices.Contains(active, want) {
			t.Fatalf("rollback missing active tool %q: %v", want, active)
		}
	}
}

func assertCoreOnlyWireRequest(t *testing.T, label string, req pigtest.Request, wantTools []string, wantPreamble string) {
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
	sysBlob, _ := json.Marshal(req.System)
	for _, forbidden := range []string{`"tool_addition"`, `"tool_removal"`, `"tool_definition"`} {
		if strings.Contains(string(msgsBlob), forbidden) {
			t.Fatalf("%s: messages still contain %s:\n%s", label, forbidden, msgsBlob)
		}
	}
	for _, forbidden := range []string{`"name":"__pi_deferred_placeholder__"`, `"name":"tool_search"`, `"name":"codemode"`, `"name":"mcp__dyna__session"`} {
		if strings.Contains(string(toolsBlob), forbidden) {
			t.Fatalf("%s: top-level tools still contain %s:\n%s", label, forbidden, toolsBlob)
		}
	}
	for _, forbidden := range []string{"Boxes have no gh", "mcp__github__", "deferred_tools", "tool_search", "mcp__dyna__session"} {
		if strings.Contains(string(sysBlob), forbidden) {
			t.Fatalf("%s: system prompt leaked %q:\n%s", label, forbidden, sysBlob)
		}
	}
	if strings.Contains(string(msgsBlob), "-Boxes have no gh") || strings.Contains(string(msgsBlob), "Changed section preamble:") {
		t.Fatalf("%s: messages leaked stale preamble deletion hunk:\n%s", label, msgsBlob)
	}
	if wantPreamble != "" && !strings.Contains(string(sysBlob), wantPreamble) {
		t.Fatalf("%s: system prompt missing active core preamble %q:\n%s", label, wantPreamble, sysBlob)
	}
	_ = contract.CoreTools
}
