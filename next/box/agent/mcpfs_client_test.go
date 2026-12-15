package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcpfs"
	"github.com/resident-labs/dyna/contract"
)

func startFixtureMCPHTTP(t *testing.T, label string) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: label, Version: "1.0"}, nil)
	type echoArgs struct {
		Msg string `json:"msg"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "Echo " + label}, func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: label + ":" + args.Msg}}}, nil, nil
	})
	srv.AddResource(&mcp.Resource{URI: "res://info.txt", Name: "info", Description: "Info for " + label}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "resource-" + label}}}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return ts
}

func TestMCPCatalogLiveRefreshBindingsInvokeAndScope(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir, err := os.MkdirTemp("", "dyna-mcpcat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	ctrl := filepath.Join(dir, "control.sock")
	d := mcpfs.NewDaemon(mcpfs.DaemonConfig{
		ControlSocket: ctrl,
		SocketsDir:    filepath.Join(dir, "sockets"),
		SkipMount:     true,
	})
	go func() { _ = d.Serve(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ctrl); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mcpfs daemon control socket did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	sockPath, err := mcpfs.Register(ctx, ctrl, "box_test_1")
	if err != nil {
		t.Fatalf("register scope: %v", err)
	}

	tsA := startFixtureMCPHTTP(t, "alpha")
	tsB := startFixtureMCPHTTP(t, "beta")
	// Broken peer hangs until canceled; healthy peer must still discover promptly.
	unblockBroken := make(chan struct{})
	broken := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblockBroken:
		}
	}))
	t.Cleanup(func() {
		close(unblockBroken)
		broken.CloseClientConnections()
		broken.Close()
	})

	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	cat := newMCPCatalog(ctx, comp, sockPath, nil)
	cat.discover = 2 * time.Second
	defer cat.Close()
	go cat.Run(ctx)

	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"alpha":  {URL: tsA.URL},
		"broken": {URL: broken.URL},
		"secret": {URL: tsB.URL, RootOnly: true},
	}); err != nil {
		t.Fatalf("initial Apply: %v", err)
	}

	// Wait for alpha and secret to discover despite broken peer hanging.
	var alphaBind1 string
	deadline = time.Now().Add(3 * time.Second)
	for {
		cat.mu.Lock()
		a := cat.catalogs["alpha"]
		s := cat.catalogs["secret"]
		cat.mu.Unlock()
		if len(a.Tools) == 1 && len(s.Tools) == 1 {
			alphaBind1 = a.Binding
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("healthy servers did not discover despite broken peer: alpha=%+v secret=%+v", a, s)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if alphaBind1 == "" {
		t.Fatal("alpha binding was empty")
	}

	// Verify sibling update keeps alpha's opaque Binding identical.
	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"alpha": {URL: tsA.URL},
		"beta":  {URL: tsB.URL},
	}); err != nil {
		t.Fatalf("sibling Apply: %v", err)
	}
	cat.mu.Lock()
	alphaBind2 := cat.bindings["alpha"].id
	cat.mu.Unlock()
	if alphaBind2 != alphaBind1 {
		t.Fatalf("unchanged alpha binding changed on sibling update: %q != %q", alphaBind2, alphaBind1)
	}

	// Removing alpha then re-adding identical alpha MUST produce a brand-new Binding.
	if err := cat.Apply(ctx, map[string]compute.MCPServer{"beta": {URL: tsB.URL}}); err != nil {
		t.Fatalf("remove alpha Apply: %v", err)
	}
	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"alpha":  {URL: tsA.URL},
		"secret": {URL: tsB.URL, RootOnly: true},
	}); err != nil {
		t.Fatalf("re-add alpha Apply: %v", err)
	}
	cat.mu.Lock()
	alphaBind3 := cat.bindings["alpha"].id
	cat.mu.Unlock()
	if alphaBind3 == "" || alphaBind3 == alphaBind1 {
		t.Fatalf("re-added alpha reused old binding: %q", alphaBind3)
	}

	// Verify workflow-agent /box/mcp path scoping with root-only server present.
	if err := cat.CheckAgentPath(contract.ToolScope{Agent: "ag1"}, "alpha/tools/echo"); err != nil {
		t.Fatalf("non-root-only server path rejected: %v", err)
	}
	if err := cat.CheckAgentPath(contract.ToolScope{Agent: "ag1"}, "secret/resources/res/info.txt"); err == nil {
		t.Fatal("root-only server path allowed for workflow agent")
	}
	if err := cat.CheckAgentPath(contract.ToolScope{Agent: "ag1"}, "search"); err == nil {
		t.Fatal("mixed search file allowed for workflow agent in root box with root-only server")
	}

	// Verify callsocket (/v1/mcp.invoke) allows root-only when mcpAllowRoot=true,
	// while runsocket (/v1/mcp.invoke) allows alpha and refuses secret (403).
	client := fileClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	client.mcpAllowRoot = true
	client.mcpInvoke = func(rctx context.Context, server, tool string, args json.RawMessage, allowRoot bool) (contract.MCPInvokeResponse, *contract.Error) {
		return comp.CallTool(rctx, ctx, server, tool, args, allowRoot)
	}

	callSock, err := client.sessionShell(filepath.Join(dir, "calls"), nil)("turn_1", "c1", "c1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer callSock.Close()
	sessHTTP := unixHTTPClient(callSock.Socket)
	resp, err := sessHTTP.Post("http://dyna"+contract.MCPInvokePath, "application/json", strings.NewReader(`{"server":"secret","tool":"echo","arguments":{"msg":"hi"}}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "beta:hi") {
		t.Fatalf("root session invoke secret: status=%d body=%s", resp.StatusCode, body)
	}

	runSockPath, err := client.agentSocket(ctx, filepath.Join(dir, "runs"), "ag_1")
	if err != nil {
		t.Fatal(err)
	}
	agentHTTP := unixHTTPClient(runSockPath)
	resp, err = agentHTTP.Post("http://dyna"+contract.MCPInvokePath, "application/json", strings.NewReader(`{"server":"alpha","tool":"echo","arguments":{"msg":"ok"}}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "alpha:ok") {
		t.Fatalf("workflow agent invoke alpha: status=%d body=%s", resp.StatusCode, body)
	}
	resp, err = agentHTTP.Post("http://dyna"+contract.MCPInvokePath, "application/json", strings.NewReader(`{"server":"secret","tool":"echo","arguments":{"msg":"nope"}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("workflow agent invoke root-only secret: status=%d, want 403", resp.StatusCode)
	}
}
