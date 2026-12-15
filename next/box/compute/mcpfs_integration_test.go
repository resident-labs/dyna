package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/contract"
)

func testMCPHTTPServer(t *testing.T, onPing func()) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-mcp", Version: "1.0"}, nil)
	type pingArgs struct {
		Count int64 `json:"count"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "ping", Description: "Echo a count"}, func(_ context.Context, _ *mcp.CallToolRequest, args pingArgs) (*mcp.CallToolResult, any, error) {
		if onPing != nil {
			onPing()
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, map[string]any{"count": args.Count}, nil
	})
	srv.AddResource(&mcp.Resource{URI: "docs://guide.md", Name: "guide", Description: "Guide doc", MIMEType: "text/markdown"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/markdown", Text: "# Hello"}}}, nil
	})
	srv.AddResource(&mcp.Resource{URI: "skill://deploy/SKILL.md", Name: "SKILL.md", Description: "Deploy skill"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "deploy steps"}}}, nil
	})
	srv.AddResource(&mcp.Resource{URI: "bin://logo.bin", Name: "logo", MIMEType: "application/octet-stream"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Blob: []byte{0x01, 0x02, 0x03}}}}, nil
	})
	srv.AddResource(&mcp.Resource{URI: "multi://parts", Name: "parts", Description: "Multipart resource"}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
			{URI: "multi://parts#1", MIMEType: "text/plain", Text: "part1"},
			{URI: "multi://parts#2", MIMEType: "application/octet-stream", Blob: []byte{0x04, 0x05}},
		}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func TestServerDiscoverCallReadAndLiveSetMCP(t *testing.T) {
	ctx := t.Context()
	var pings atomic.Int32
	tsA := testMCPHTTPServer(t, func() { pings.Add(1) })
	tsB := testMCPHTTPServer(t, nil)

	s := &Server{
		Dir: t.TempDir(),
		MCP: map[string]MCPServer{
			"docs":   {URL: tsA.URL, Binding: "bind-docs-1"},
			"secret": {URL: tsB.URL, RootOnly: true, Binding: "bind-secret-1"},
		},
	}
	defer s.CloseMCP()

	cat, err := s.DiscoverServer(ctx, ctx, "docs", "bind-docs-1")
	if err != nil {
		t.Fatalf("DiscoverServer: %v", err)
	}
	if cat.Binding != "bind-docs-1" || cat.Name != "docs" || len(cat.Tools) != 1 || cat.Tools[0].Name != "ping" {
		t.Fatalf("unexpected catalog tools: %+v", cat)
	}
	if len(cat.Resources) != 4 {
		t.Fatalf("expected 4 resources, got %+v", cat.Resources)
	}
	sawSkill := false
	for _, r := range cat.Resources {
		if r.URI == "skill://deploy/SKILL.md" && r.Skill {
			sawSkill = true
		}
	}
	if !sawSkill {
		t.Fatalf("skill:// resource not marked Skill=true: %+v", cat.Resources)
	}

	// CallTool succeeds for matching binding and preserves numbers.
	res, problem := s.CallTool(ctx, ctx, "docs", "ping", json.RawMessage(`{"count":42}`), false, "bind-docs-1")
	if problem != nil || res.IsError || !strings.Contains(string(res.Result), `"count":42`) || pings.Load() != 1 {
		t.Fatalf("CallTool docs: res=%+v problem=%v pings=%d", res, problem, pings.Load())
	}

	// Stale binding is refused before execution.
	if _, problem := s.CallTool(ctx, ctx, "docs", "ping", json.RawMessage(`{"count":99}`), false, "bind-docs-old"); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("CallTool stale binding: problem=%v, want stale", problem)
	}
	if pings.Load() != 1 {
		t.Fatalf("stale binding still invoked upstream: pings=%d", pings.Load())
	}

	// RootOnly server is refused when allowRootOnly is false, allowed when true.
	if _, problem := s.CallTool(ctx, ctx, "secret", "ping", json.RawMessage(`{"count":1}`), false, "bind-secret-1"); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("CallTool root-only without permission: problem=%v, want forbidden", problem)
	}
	if _, problem := s.CallTool(ctx, ctx, "secret", "ping", json.RawMessage(`{"count":1}`), true, "bind-secret-1"); problem != nil {
		t.Fatalf("CallTool root-only with permission: problem=%v", problem)
	}

	// ReadResource returns text, binary blobs, and JSON array for multipart replies.
	text, err := s.ReadResource(ctx, ctx, "docs", "docs://guide.md", false, "bind-docs-1")
	if err != nil || string(text) != "# Hello" {
		t.Fatalf("ReadResource text: %q err=%v", text, err)
	}
	blob, err := s.ReadResource(ctx, ctx, "docs", "bin://logo.bin", false, "bind-docs-1")
	if err != nil || !bytes.Equal(blob, []byte{1, 2, 3}) {
		t.Fatalf("ReadResource blob: %v err=%v", blob, err)
	}
	multi, err := s.ReadResource(ctx, ctx, "docs", "multi://parts", false, "bind-docs-1")
	if err != nil {
		t.Fatalf("ReadResource multipart: %v", err)
	}
	var blocks []map[string]any
	if err := json.Unmarshal(multi, &blocks); err != nil || len(blocks) != 2 || blocks[0]["text"] != "part1" {
		t.Fatalf("multipart resource did not preserve JSON array of blocks: %s err=%v", string(multi), err)
	}
	if _, err := s.ReadResource(ctx, ctx, "docs", "docs://guide.md", false, "bind-docs-old"); err == nil {
		t.Fatal("ReadResource allowed stale binding")
	}

	// SetMCP removes secret while preserving docs's live upstream.
	s.mu.Lock()
	docsUpstreamBefore := s.upstreams["docs"]
	s.mu.Unlock()
	s.SetMCP(map[string]MCPServer{"docs": {URL: tsA.URL, Binding: "bind-docs-1"}})
	s.mu.Lock()
	docsUpstreamAfter := s.upstreams["docs"]
	_, secretStillUp := s.upstreams["secret"]
	s.mu.Unlock()
	if docsUpstreamBefore != docsUpstreamAfter || secretStillUp {
		t.Fatalf("SetMCP did not preserve unchanged docs upstream or close secret: same=%v secretStillUp=%v", docsUpstreamBefore == docsUpstreamAfter, secretStillUp)
	}
	if _, err := s.ReadResource(ctx, ctx, "secret", "docs://guide.md", true, "bind-secret-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed server ReadResource err = %v, want os.ErrNotExist", err)
	}
}

// TestDiscoverSkillsListDirectoryReadAndStructuredNull exercises openai/mcpfs reference cases:
// paginated skills/list, recursive resources/directory/read, URI dedup, and explicit structuredContent: null.
func TestDiscoverSkillsListDirectoryReadAndStructuredNull(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "initialize":
			reply(map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
				"serverInfo":      map[string]any{"name": "ref-ext", "version": "1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			reply(map[string]any{"tools": []map[string]any{
				{"name": "null_struct", "description": "Returns explicit null structuredContent", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			reply(map[string]any{
				"content":           []map[string]any{{"type": "text", "text": "fallback"}},
				"structuredContent": nil,
			})
		case "resources/list":
			reply(map[string]any{"resources": []map[string]any{
				{"uri": "skill://org/demo/SKILL.md", "name": "SKILL.md", "description": "Duplicate base"},
			}})
		case "skills/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Cursor == "" {
				reply(map[string]any{
					"skills": []map[string]any{
						{"uri": "skill://org/demo/SKILL.md", "name": "demo", "description": "Org demo skill"},
						{"uri": "repo://team/manual/SKILL.md", "name": "manual", "description": "Repo manual skill"},
					},
					"nextCursor": "page2",
				})
			} else {
				reply(map[string]any{
					"skills": []map[string]any{
						{"uri": "skill://live/refs/today", "name": "today", "description": "Live ref"},
					},
				})
			}
		case "resources/directory/read":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.URI {
			case "skill://live/refs/today":
				reply(map[string]any{"entries": []map[string]any{
					{"uri": "skill://live/refs/today/notes.md", "name": "notes.md", "description": "Daily notes"},
				}})
			default:
				reply(map[string]any{"entries": []any{}})
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		}
	}))
	t.Cleanup(ts.Close)

	s := &Server{
		Dir: t.TempDir(),
		MCP: map[string]MCPServer{"ref": {URL: ts.URL, Binding: "bind-ref-1"}},
	}
	defer s.CloseMCP()

	cat, err := s.DiscoverServer(t.Context(), t.Context(), "ref", "bind-ref-1")
	if err != nil {
		t.Fatalf("DiscoverServer ref: %v", err)
	}
	// Verify deduplication of skill://org/demo/SKILL.md and presence of all extension skills + dynamic child.
	seen := map[string]int{}
	for _, r := range cat.Resources {
		seen[r.URI]++
	}
	for _, want := range []string{
		"skill://org/demo/SKILL.md",
		"repo://team/manual/SKILL.md",
		"skill://live/refs/today/notes.md",
	} {
		if seen[want] != 1 {
			t.Fatalf("URI %s count = %d, want 1 (catalog=%+v)", want, seen[want], cat)
		}
	}
	// Verify raw CallTool preserves explicit `"structuredContent":null` verbatim!
	res, problem := s.CallTool(t.Context(), t.Context(), "ref", "null_struct", json.RawMessage(`{}`), false, "bind-ref-1")
	if problem != nil || !strings.Contains(string(res.Result), `"structuredContent":null`) {
		t.Fatalf("explicit structuredContent:null lost: res=%s problem=%v", string(res.Result), problem)
	}
}

func TestWorkflowAgentMCPFileScopeEnforcement(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	runDir := filepath.Join(dir, "run", "mcpfs")
	tree := filepath.Join(runDir, "tree")
	mount := filepath.Join(dir, "mcp")
	if err := os.MkdirAll(filepath.Join(tree, "public", "resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tree, mount); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "public", "resources", "ok.txt"), []byte("public-secret-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "readme.txt"), []byte("checkout-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, " note.txt "), []byte("spaced-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "public", "resources", "ok.txt"), filepath.Join(work, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "public", "resources", "ok.txt"), filepath.Join(work, "bad link.txt")); err != nil {
		t.Fatal(err)
	}

	exec := New(nil)
	exec.MCPMount = mount
	exec.MCPRunDir = runDir

	marshal := func(m map[string]any) json.RawMessage {
		b, _ := json.Marshal(m)
		return b
	}

	// Read-only workflow agent cannot read public alias (/box/mcp), resolved tree (/run/dyna/mcpfs/tree),
	// symlink (including Unicode-space normalized names), PiG @/file:// path variants, OR traverse parent dirs!
	roScope := contract.ToolScope{Dir: work, Agent: "ag_ro", Tools: contract.AgentReadOnlyTools}
	for _, blocked := range []string{
		filepath.Join(mount, "public", "resources", "ok.txt"),
		filepath.Join(tree, "public", "resources", "ok.txt"),
		"@" + filepath.Join(mount, "public", "resources", "ok.txt"),
		"file://" + filepath.Join(mount, "public", "resources", "ok.txt"),
		"@" + filepath.Join(tree, "public", "resources", "ok.txt"),
		"link.txt",
		"@link.txt",
		"bad\u00A0link.txt",
		"@bad\u202Flink.txt",
	} {
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "read", Args: marshal(map[string]any{"path": blocked})}); res.Error == "" {
			t.Fatalf("read-only agent read %s: %+v", blocked, res)
		}
	}
	// Normal checkout file with leading/trailing spaces is NOT trimmed and still reads cleanly!
	if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "read", Args: marshal(map[string]any{"path": " note.txt "})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "spaced-content") {
		t.Fatalf("read-only agent failed to read spaced checkout file: %+v", res)
	}
	for _, parent := range []string{dir, filepath.Dir(runDir)} {
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "grep", Args: marshal(map[string]any{"pattern": "public-secret-token", "path": parent})}); res.Error == "" {
			t.Fatalf("read-only agent grepped parent dir %s: %+v", parent, res)
		}
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "find", Args: marshal(map[string]any{"pattern": "*ok*", "path": parent})}); res.Error == "" {
			t.Fatalf("read-only agent ran find on parent dir %s: %+v", parent, res)
		}
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "ls", Args: marshal(map[string]any{"path": parent})}); res.Error == "" {
			t.Fatalf("read-only agent ran ls on parent dir %s: %+v", parent, res)
		}
	}

	// Read-only workflow agent STILL works normally inside its checkout (read, grep, find, ls).
	if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "read", Args: marshal(map[string]any{"path": "readme.txt"})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "checkout-content") {
		t.Fatalf("read-only agent failed to read checkout file: %+v", res)
	}
	if _, err := osexec.LookPath("rg"); err == nil {
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "grep", Args: marshal(map[string]any{"pattern": "checkout-content", "path": work})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "checkout-content") {
			t.Fatalf("read-only agent failed to grep checkout dir: %+v", res)
		}
	}
	if _, fdErr := osexec.LookPath("fd"); fdErr == nil {
		if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "find", Args: marshal(map[string]any{"pattern": "readme.txt", "path": work})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "readme.txt") {
			t.Fatalf("read-only agent failed to find in checkout dir: %+v", res)
		}
	}
	if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "ls", Args: marshal(map[string]any{"path": work})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "readme.txt") {
		t.Fatalf("read-only agent failed to ls checkout dir: %+v", res)
	}

	// Writable workflow agent can read shared /box/mcp files normally (via alias or resolved tree).
	rwScope := contract.ToolScope{Dir: work, Agent: "ag_rw", Tools: contract.AgentTools}
	if res := exec.Call(t.Context(), rwScope, contract.ToolRequest{Tool: "read", Args: marshal(map[string]any{"path": filepath.Join(mount, "public", "resources", "ok.txt")})}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "public-secret-token") {
		t.Fatalf("writable agent failed to read shared /box/mcp file: %+v", res)
	}
}

func TestStdioMCPHelper(t *testing.T) {
	if os.Getenv("DYNA_TEST_STDIO_MCP") != "1" {
		return
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stdio-fixture", Version: "1.0"}, nil)
	type addArgs struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "add", Description: "Add two numbers"}, func(_ context.Context, _ *mcp.CallToolRequest, args addArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sum"}}}, map[string]any{"sum": args.A + args.B}, nil
	})
	srv.AddResource(&mcp.Resource{URI: "stdio://readme.txt", Name: "readme", Description: "Stdio readme"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "from-stdio"}}}, nil
	})
	_ = srv.Run(context.Background(), &mcp.StdioTransport{})
	os.Exit(0)
}

func TestCommandStdioMCPDiscoverCallReadAndRemove(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DYNA_TEST_STDIO_MCP", "1")
	ctx := t.Context()
	s := &Server{
		Dir: t.TempDir(),
		MCP: map[string]MCPServer{
			"local": {Command: exe, Args: []string{"-test.run=^TestStdioMCPHelper$"}, Binding: "bind-stdio-1"},
		},
	}
	defer s.CloseMCP()

	cat, err := s.DiscoverServer(ctx, ctx, "local", "bind-stdio-1")
	if err != nil {
		t.Fatalf("DiscoverServer stdio: %v", err)
	}
	if len(cat.Tools) != 1 || cat.Tools[0].Name != "add" || len(cat.Resources) != 1 || cat.Resources[0].URI != "stdio://readme.txt" {
		t.Fatalf("unexpected stdio catalog: %+v", cat)
	}
	res, problem := s.CallTool(ctx, ctx, "local", "add", json.RawMessage(`{"a":3,"b":4}`), false, "bind-stdio-1")
	if problem != nil || res.IsError || !strings.Contains(string(res.Result), `"sum":7`) {
		t.Fatalf("CallTool stdio: res=%+v problem=%v", res, problem)
	}
	data, err := s.ReadResource(ctx, ctx, "local", "stdio://readme.txt", false, "bind-stdio-1")
	if err != nil || string(data) != "from-stdio" {
		t.Fatalf("ReadResource stdio: %q err=%v", data, err)
	}
	// Removing the command server shuts down its upstream cleanly and refuses subsequent reads.
	s.SetMCP(nil)
	if _, err := s.ReadResource(ctx, ctx, "local", "stdio://readme.txt", false, "bind-stdio-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed stdio server ReadResource err=%v, want os.ErrNotExist", err)
	}
}

func TestLegacyComputeMCPBindingAndOldWireCompat(t *testing.T) {
	ctx := t.Context()
	ts := testMCPHTTPServer(t, nil)
	s := &Server{
		Dir: t.TempDir(),
		MCP: map[string]MCPServer{
			"docs": {URL: ts.URL, Binding: "bind-v2"},
		},
	}
	defer s.CloseMCP()
	body := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)

	// Stale binding on legacy ComputeMCP is rejected with ErrStale.
	if _, problem := s.mcp(ctx, ctx, contract.ComputeMCP{Server: "docs", Binding: "bind-v1", Body: body}); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("legacy ComputeMCP stale binding: problem=%v, want stale", problem)
	}
	// Matching binding succeeds.
	if raw, problem := s.mcp(ctx, ctx, contract.ComputeMCP{Server: "docs", Binding: "bind-v2", Body: body}); problem != nil || !strings.Contains(string(raw), `"ping"`) {
		t.Fatalf("legacy ComputeMCP current binding: raw=%s problem=%v", string(raw), problem)
	}
	// Empty binding (from an older engine without Binding) still succeeds.
	if raw, problem := s.mcp(ctx, ctx, contract.ComputeMCP{Server: "docs", Body: body}); problem != nil || !strings.Contains(string(raw), `"ping"`) {
		t.Fatalf("legacy ComputeMCP empty binding (old engine): raw=%s problem=%v", string(raw), problem)
	}
	// Wire compatibility: an older compute box without the Binding field unmarshals cleanly.
	wireBytes, err := json.Marshal(contract.ComputeMCP{Server: "docs", Binding: "bind-v2", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	var oldWire struct {
		Server string          `json:"server"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(wireBytes, &oldWire); err != nil || oldWire.Server != "docs" || len(oldWire.Body) == 0 {
		t.Fatalf("old compute wire unmarshal failed: err=%v got=%+v", err, oldWire)
	}
}
