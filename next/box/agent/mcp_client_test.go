package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/skills"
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

// Removing a root-only server mid-package-install never restores it without RootOnly.
func TestAddonStartSingleReadPreventsRootOnlyLossDuringInstall(t *testing.T) {
	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "room.tar.gz")
	writeMCPBundle := func(items []contract.Addon) {
		a := skills.NewArchive()
		raw, _ := json.Marshal(skills.List{Items: items})
		if err := a.Add(skills.ListFile, 0o600, raw); err != nil {
			t.Fatal(err)
		}
		data, err := a.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bundlePath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMCPBundle([]contract.Addon{
		{Kind: contract.AddonPackage, Name: "pkg1", Source: "npm:pkg1@1.0.0"},
		{Kind: contract.AddonMCP, Name: "secret", URL: "http://127.0.0.1:9999/mcp", RootOnly: true, Binding: "b-root-1"},
	})

	start := addonStart{
		Root:     true,
		Bundles:  []string{bundlePath},
		Skills:   filepath.Join(dir, "skills"),
		Settings: filepath.Join(dir, "settings.json"),
		Cache:    filepath.Join(dir, "cache"),
		Install: func(_ context.Context, unpacked, _ string) error {
			// Remove the root-only server from the bundle while package install runs!
			writeMCPBundle([]contract.Addon{
				{Kind: contract.AddonPackage, Name: "pkg1", Source: "npm:pkg1@1.0.0"},
			})
			return os.MkdirAll(filepath.Join(unpacked, "npm", "node_modules", "pkg1"), 0o700)
		},
	}
	roomMCP, _, err := start.apply(t.Context())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	srv, ok := roomMCP["secret"]
	if !ok || !srv.RootOnly || srv.Binding != "b-root-1" {
		t.Fatalf("single-read apply lost RootOnly or Binding: %+v ok=%v", srv, ok)
	}
}

// TestConcurrentShellRootAndWorkflowAgentsLiveAuth exercises real shell commands (`bash`/`sh` +
// compiled `dyna` binary) concurrently across root session, writable workflow agent, and read-only
// workflow agent, plus live revocation, stale binding rejection.
func TestConcurrentShellRootAndWorkflowAgentsLiveAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir, err := os.MkdirTemp("", "dyna-mcp-shell-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// Build real dyna CLI binary once for actual shell invocation tests.
	dynaBin := filepath.Join(dir, "dyna")
	build := exec.CommandContext(ctx, "go", "build", "-o", dynaBin, "../../cmd/dyna")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dyna CLI: %v\n%s", err, out)
	}

	tsShared := startFixtureMCPHTTP(t, "shared")
	tsSecret := startFixtureMCPHTTP(t, "secret")

	// Live engine-side authorization state (simulating Service.MCPAuthorize with durable bindings).
	var authMu sync.Mutex
	activeWorkspace := "ws-live-1"
	activeTurn := contract.TurnID("turn-1")
	liveBindings := map[string]struct {
		rootOnly bool
		binding  string
	}{
		"shared": {rootOnly: false, binding: "bind-shared-v1"},
		"secret": {rootOnly: true, binding: "bind-secret-v1"},
	}
	agentReadOnly := map[contract.AgentID]bool{
		"ag_rw": false,
		"ag_ro": true,
	}

	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/"+string(contract.MethodMCPAuthorize) {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req contract.MCPAuthorizeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		authMu.Lock()
		defer authMu.Unlock()
		deny := func(status int, code contract.ErrorCode, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(contract.Error{Code: code, Message: msg})
		}
		if req.Workspace != activeWorkspace {
			deny(http.StatusConflict, contract.ErrStale, "stale workspace")
			return
		}
		allowRoot := false
		if req.Agent != "" {
			ro, ok := agentReadOnly[req.Agent]
			if !ok || ro {
				deny(http.StatusForbidden, contract.ErrForbidden, "read-only workflow agents cannot access MCP")
				return
			}
			allowRoot = false
		} else {
			if req.Turn != activeTurn || req.ToolCallID == "" {
				deny(http.StatusConflict, contract.ErrStale, "stale turn")
				return
			}
			allowRoot = true
		}
		if req.Action == "catalog" {
			allowed := map[string]string{}
			for name, g := range liveBindings {
				if g.rootOnly && !allowRoot {
					continue
				}
				if req.Server != "" && req.Server != name {
					continue
				}
				allowed[name] = g.binding
			}
			if req.Server != "" && len(allowed) == 0 {
				deny(http.StatusForbidden, contract.ErrForbidden, "not authorized")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(contract.MCPAuthorizeResponse{Allowed: true, AllowedServers: allowed})
			return
		}
		g, ok := liveBindings[req.Server]
		if !ok || (g.rootOnly && !allowRoot) {
			deny(http.StatusForbidden, contract.ErrForbidden, "not authorized")
			return
		}
		if req.Binding != "" && req.Binding != g.binding {
			deny(http.StatusConflict, contract.ErrStale, "stale binding")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(contract.MCPAuthorizeResponse{Allowed: true, RootOnly: g.rootOnly, Binding: g.binding})
	})

	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	cat := newMCPCatalog(ctx, comp, nil)
	defer cat.Close()

	cat.Apply(map[string]compute.MCPServer{
		"shared": {URL: tsShared.URL, Binding: "bind-shared-v1"},
		"secret": {URL: tsSecret.URL, RootOnly: true, Binding: "bind-secret-v1"},
	})
	// Wait for discovery of both servers.
	deadline := time.Now().Add(3 * time.Second)
	for {
		cat.mu.Lock()
		ok := len(cat.catalogs["shared"].Tools) == 1 && len(cat.catalogs["secret"].Tools) == 1
		cat.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("discovery timed out")
		}
		time.Sleep(15 * time.Millisecond)
	}

	if got := cat.roomToolNames(); !slices.Equal(got, []string{"shared/echo"}) {
		t.Fatalf("shared tools: %v", got)
	}
	wireBoxMCPHandlers(client, ctx, activeWorkspace, comp, cat)

	rootSock, err := client.sessionShell(filepath.Join(dir, "calls"), nil)(activeTurn, "call-1", "call-1")
	if err != nil {
		t.Fatal(err)
	}
	defer rootSock.Close()
	rwSock, err := client.agentSocket(ctx, filepath.Join(dir, "runs"), "ag_rw")
	if err != nil {
		t.Fatal(err)
	}
	roSock, err := client.agentSocket(ctx, filepath.Join(dir, "runs"), "ag_ro")
	if err != nil {
		t.Fatal(err)
	}

	runShell := func(sock, script string) (string, error) {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(), "DYNA_SOCKET="+sock, "DYNA="+dynaBin)
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		return buf.String(), err
	}

	// Run root, writable workflow agent, and read-only workflow agent concurrently via real shell!
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	wg.Add(3)
	go func() {
		defer wg.Done()
		out, err := runShell(rootSock.Socket, `"$DYNA" mcp invoke --server secret --tool echo '{"msg":"root"}' && "$DYNA" mcp read secret res://info.txt && "$DYNA" mcp search secret`)
		if err != nil || !strings.Contains(out, "secret:root") || !strings.Contains(out, "resource-secret") || !strings.Contains(out, "secret\techo") {
			errs <- errors.New("root shell failed: " + out)
		}
	}()
	go func() {
		defer wg.Done()
		out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo '{"msg":"rw"}'`)
		if err != nil || out != "shared:rw" {
			errs <- errors.New("rw agent shared invoke failed: " + out)
		}
		if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server secret --tool echo '{"msg":"steal"}'`); err == nil {
			errs <- errors.New("rw agent invoked root-only secret: " + out)
		}
		if out, err := runShell(rwSock, `"$DYNA" mcp show secret`); err == nil {
			errs <- errors.New("rw agent showed root-only secret: " + out)
		}
	}()
	go func() {
		defer wg.Done()
		if out, err := runShell(roSock, `"$DYNA" mcp invoke --server shared --tool echo '{"msg":"ro"}'`); err == nil {
			errs <- errors.New("ro agent invoked shared: " + out)
		}
		if out, err := runShell(roSock, `"$DYNA" mcp search shared`); err == nil {
			errs <- errors.New("ro agent searched catalog: " + out)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Rotate durable engine binding AND update box to v2:
	// 1) A lagged call carrying --binding bind-shared-v1 MUST still be rejected as stale!
	// 2) An ordinary direct CLI call (no --binding) succeeds on the new v2 incarnation!
	authMu.Lock()
	liveBindings["shared"] = struct {
		rootOnly bool
		binding  string
	}{rootOnly: false, binding: "bind-shared-v2"}
	authMu.Unlock()
	if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo '{"msg":"stale"}'`); err == nil || !strings.Contains(out, "stale") {
		t.Fatalf("stale box binding was not rejected: err=%v out=%q", err, out)
	}
	cat.Apply(map[string]compute.MCPServer{
		"shared": {URL: tsShared.URL, Binding: "bind-shared-v2"},
		"secret": {URL: tsSecret.URL, RootOnly: true, Binding: "bind-secret-v1"},
	})
	if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo --binding bind-shared-v1 '{"msg":"lagged"}'`); err == nil || !strings.Contains(out, "stale") {
		t.Fatalf("lagged call --binding was not rejected after box refreshed to v2: err=%v out=%q", err, out)
	}
	if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo --binding bind-shared-v2 '{"msg":"fresh"}'`); err != nil || out != "shared:fresh" {
		t.Fatalf("fresh call --binding failed on v2: err=%v out=%q", err, out)
	}

}
