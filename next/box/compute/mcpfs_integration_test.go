package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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
			"docs":   {URL: tsA.URL},
			"secret": {URL: tsB.URL, RootOnly: true},
		},
	}
	defer s.CloseMCP()

	cat, err := s.DiscoverServer(ctx, ctx, "docs", "bind-1")
	if err != nil {
		t.Fatalf("DiscoverServer: %v", err)
	}
	if cat.Binding != "bind-1" || cat.Name != "docs" || len(cat.Tools) != 1 || cat.Tools[0].Name != "ping" {
		t.Fatalf("unexpected catalog tools: %+v", cat)
	}
	if len(cat.Resources) != 3 {
		t.Fatalf("expected 3 resources, got %+v", cat.Resources)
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

	// CallTool succeeds for normal server and preserves numbers.
	res, problem := s.CallTool(ctx, ctx, "docs", "ping", json.RawMessage(`{"count":42}`), false)
	if problem != nil || res.IsError || !strings.Contains(string(res.Result), `"count":42`) || pings.Load() != 1 {
		t.Fatalf("CallTool docs: res=%+v problem=%v pings=%d", res, problem, pings.Load())
	}

	// RootOnly server is refused when allowRootOnly is false, allowed when true.
	if _, problem := s.CallTool(ctx, ctx, "secret", "ping", json.RawMessage(`{"count":1}`), false); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("CallTool root-only without permission: problem=%v, want forbidden", problem)
	}
	if _, problem := s.CallTool(ctx, ctx, "secret", "ping", json.RawMessage(`{"count":1}`), true); problem != nil {
		t.Fatalf("CallTool root-only with permission: problem=%v", problem)
	}

	// ReadResource returns text and binary blobs.
	text, err := s.ReadResource(ctx, ctx, "docs", "docs://guide.md")
	if err != nil || string(text) != "# Hello" {
		t.Fatalf("ReadResource text: %q err=%v", text, err)
	}
	blob, err := s.ReadResource(ctx, ctx, "docs", "bin://logo.bin")
	if err != nil || !bytes.Equal(blob, []byte{1, 2, 3}) {
		t.Fatalf("ReadResource blob: %v err=%v", blob, err)
	}

	// SetMCP removes secret while preserving docs's live upstream.
	s.mu.Lock()
	docsUpstreamBefore := s.upstreams["docs"]
	s.mu.Unlock()
	s.SetMCP(map[string]MCPServer{"docs": {URL: tsA.URL}})
	s.mu.Lock()
	docsUpstreamAfter := s.upstreams["docs"]
	_, secretStillUp := s.upstreams["secret"]
	s.mu.Unlock()
	if docsUpstreamBefore != docsUpstreamAfter || secretStillUp {
		t.Fatalf("SetMCP did not preserve unchanged docs upstream or close secret: same=%v secretStillUp=%v", docsUpstreamBefore == docsUpstreamAfter, secretStillUp)
	}
	if _, err := s.ReadResource(ctx, ctx, "secret", "docs://guide.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed server ReadResource err = %v, want os.ErrNotExist", err)
	}
}

func TestWorkflowAgentMCPFileScopeEnforcement(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	mount := filepath.Join(dir, "mcp")
	if err := os.MkdirAll(filepath.Join(mount, "public", "resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mount, "secret", "resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "public", "resources", "ok.txt"), []byte("public data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "secret", "resources", "priv.txt"), []byte("root secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "secret", "resources", "priv.txt"), filepath.Join(work, "link.txt")); err != nil {
		t.Fatal(err)
	}

	exec := New(nil)
	exec.MCPMount = mount
	exec.CheckAgentMCPPath = func(_ contract.ToolScope, rel string) error {
		if rel == "secret" || strings.HasPrefix(rel, "secret/") {
			return errors.New("root-only MCP server secret is not accessible to workflow agents")
		}
		return nil
	}

	readArgs := func(p string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{"path": p})
		return b
	}

	// Read-only workflow agent cannot read ANY file under /box/mcp (directly or via symlink).
	roScope := contract.ToolScope{Dir: work, Agent: "ag_ro", Tools: contract.AgentReadOnlyTools}
	if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "read", Args: readArgs(filepath.Join(mount, "public", "resources", "ok.txt"))}); res.Error == "" {
		t.Fatalf("read-only agent read public /box/mcp file: %+v", res)
	}
	if res := exec.Call(t.Context(), roScope, contract.ToolRequest{Tool: "read", Args: readArgs("link.txt")}); res.Error == "" {
		t.Fatalf("read-only agent bypassed /box/mcp scope via symlink: %+v", res)
	}

	// Writable workflow agent can read public server, blocked on root-only server (direct and symlink).
	rwScope := contract.ToolScope{Dir: work, Agent: "ag_rw", Tools: contract.AgentTools}
	if res := exec.Call(t.Context(), rwScope, contract.ToolRequest{Tool: "read", Args: readArgs(filepath.Join(mount, "public", "resources", "ok.txt"))}); res.Error != "" || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "public data") {
		t.Fatalf("writable agent failed to read public /box/mcp file: %+v", res)
	}
	if res := exec.Call(t.Context(), rwScope, contract.ToolRequest{Tool: "read", Args: readArgs(filepath.Join(mount, "secret", "resources", "priv.txt"))}); !strings.Contains(res.Error, "root-only") {
		t.Fatalf("writable agent read root-only /box/mcp file: %+v", res)
	}
	if res := exec.Call(t.Context(), rwScope, contract.ToolRequest{Tool: "read", Args: readArgs("link.txt")}); !strings.Contains(res.Error, "root-only") {
		t.Fatalf("writable agent bypassed root-only /box/mcp scope via symlink: %+v", res)
	}

	// Session (Agent == "") reads root-only server normally.
	sessScope := contract.ToolScope{Dir: work}
	if res := exec.Call(t.Context(), sessScope, contract.ToolRequest{Tool: "read", Args: readArgs(filepath.Join(mount, "secret", "resources", "priv.txt"))}); res.Error != "" || !strings.Contains(res.Content[0].Text, "root secret") {
		t.Fatalf("session failed to read root-only /box/mcp file: %+v", res)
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
			"local": {Command: exe, Args: []string{"-test.run=^TestStdioMCPHelper$"}},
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
	res, problem := s.CallTool(ctx, ctx, "local", "add", json.RawMessage(`{"a":3,"b":4}`), false)
	if problem != nil || res.IsError || !strings.Contains(string(res.Result), `"sum":7`) {
		t.Fatalf("CallTool stdio: res=%+v problem=%v", res, problem)
	}
	data, err := s.ReadResource(ctx, ctx, "local", "stdio://readme.txt")
	if err != nil || string(data) != "from-stdio" {
		t.Fatalf("ReadResource stdio: %q err=%v", data, err)
	}
	// Removing the command server shuts down its upstream cleanly and refuses subsequent reads.
	s.SetMCP(nil)
	if _, err := s.ReadResource(ctx, ctx, "local", "stdio://readme.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed stdio server ReadResource err=%v, want os.ErrNotExist", err)
	}
}
