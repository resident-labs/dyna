package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcpfs"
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

func startSkipMountDaemon(t *testing.T, ctx context.Context, dir string) (*mcpfs.Daemon, string) {
	t.Helper()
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
			return d, ctrl
		}
		if time.Now().After(deadline) {
			t.Fatal("mcpfs daemon control socket did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestMCPCatalogSerializedPublishSharedOnlyOversizeAndRetry verifies:
//   - /box/mcp NEVER receives root-only servers (shared-only mount!).
//   - Serialized publishLoop never lets an older placeholder POST overwrite newer alpha+beta tools.
//   - Failed initial discovery retries automatically without config/binding change.
//   - An oversized server (>4 MiB) is isolated and reported while healthy siblings still publish & revoke.
func TestMCPCatalogSerializedPublishSharedOnlyOversizeAndRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir, err := os.MkdirTemp("", "dyna-mcpcat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// Proxy box socket in front of the real daemon so we can hold the very first catalog POST
	// while alpha and beta finish discovery, proving serialized publication never reverts the daemon tree!
	d, ctrl := startSkipMountDaemon(t, ctx, dir)
	realSock, err := mcpfs.Register(ctx, ctrl, "box_test_1")
	if err != nil {
		t.Fatalf("register scope: %v", err)
	}
	proxySock := filepath.Join(dir, "proxy.sock")
	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	firstCatalogEntered := make(chan struct{})
	releaseFirstCatalog := make(chan struct{})
	var catalogPosts atomic.Int32
	realClient := unixHTTPClient(realSock)
	proxySrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/catalog" && catalogPosts.Add(1) == 1 {
			close(firstCatalogEntered)
			<-releaseFirstCatalog
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, "http://mcpfs"+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := realClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})}
	go func() { _ = proxySrv.Serve(ln) }()
	t.Cleanup(func() { _ = proxySrv.Close() })

	tsA := startFixtureMCPHTTP(t, "alpha")
	tsB := startFixtureMCPHTTP(t, "beta")

	// Flaky server fails its first discovery, then succeeds on refresh with the exact same binding.
	var flakyFail atomic.Bool
	flakyFail.Store(true)
	flakyMCP := startFixtureMCPHTTP(t, "flaky")
	flakyProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if flakyFail.Load() {
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, flakyMCP.URL+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(flakyProxy.Close)

	// Huge server advertises a >4 MiB tool description; must be isolated without breaking peers.
	hugeSrv := mcp.NewServer(&mcp.Implementation{Name: "huge", Version: "1.0"}, nil)
	bigDesc := strings.Repeat("x", 4*1024*1024+1024)
	mcp.AddTool(hugeSrv, &mcp.Tool{Name: "giant", Description: bigDesc}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	tsHuge := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return hugeSrv }, nil))
	t.Cleanup(func() {
		tsHuge.CloseClientConnections()
		tsHuge.Close()
	})

	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	var notices []string
	var noticeMu sync.Mutex
	cat := newMCPCatalog(ctx, comp, proxySock, nil)
	cat.discover = 2 * time.Second
	cat.retry = 20 * time.Millisecond
	cat.notice = func(msg string) {
		noticeMu.Lock()
		notices = append(notices, msg)
		noticeMu.Unlock()
	}
	defer cat.Close()
	go cat.Run(ctx)

	initial := map[string]compute.MCPServer{
		"alpha":  {URL: tsA.URL, Binding: "bind-a-1"},
		"beta":   {URL: tsB.URL, Binding: "bind-b-1"},
		"flaky":  {URL: flakyProxy.URL, Binding: "bind-f-1"},
		"huge":   {URL: tsHuge.URL, Binding: "bind-h-1"},
		"secret": {URL: tsB.URL, RootOnly: true, Binding: "bind-s-1"},
	}
	if err := cat.Apply(ctx, initial); err != nil {
		t.Fatalf("initial Apply: %v", err)
	}

	// Hold the initial placeholder POST while alpha, beta, secret, and huge finish discovery!
	select {
	case <-firstCatalogEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("first catalog POST never arrived")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cat.mu.Lock()
		ready := len(cat.catalogs["alpha"].Tools) == 1 && len(cat.catalogs["beta"].Tools) == 1 && len(cat.catalogs["secret"].Tools) == 1 && cat.oversized["huge"]
		cat.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("discovery did not complete while first POST was held")
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Now release the stalled first POST; serialized publishLoop must still converge the daemon's
	// ACTUAL tree to alpha + beta (with tools!), omitting huge and NEVER publishing secret!
	close(releaseFirstCatalog)

	daemonHasServer := func(name string, wantTool bool) bool {
		_, tree := daemonScopeEntries(d, "box_test_1")
		if tree == nil {
			return false
		}
		hasSrv, hasTool := tree[name]
		if !hasSrv {
			return false
		}
		return !wantTool || hasTool
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if daemonHasServer("alpha", true) && daemonHasServer("beta", true) {
			break
		}
		if time.Now().After(deadline) {
			_, tree := daemonScopeEntries(d, "box_test_1")
			t.Fatalf("daemon tree never converged to alpha+beta tools: %v", tree)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !daemonHasServer("dyna", true) {
		t.Fatal("built-in dyna server was not published onto /box/mcp daemon tree")
	}
	if daemonHasServer("secret", false) {
		t.Fatal("root-only server secret leaked onto shared /box/mcp daemon tree")
	}
	if daemonHasServer("huge", false) {
		t.Fatal("oversized server huge was not isolated from /box/mcp daemon tree")
	}
	noticeMu.Lock()
	sawOversizeNotice := len(notices) > 0
	noticeMu.Unlock()
	if !sawOversizeNotice {
		t.Fatal("expected notice for oversized server")
	}

	// AuthorizedCatalog for root INCLUDES built-in dyna and secret, while filtering by server returns only that server.
	rootAuth := cat.AuthorizedCatalog(map[string]string{"alpha": "bind-a-1", "secret": "bind-s-1"}, "")
	if len(rootAuth) != 3 || rootAuth[0].Name != "alpha" || rootAuth[1].Name != "dyna" || rootAuth[2].Name != "secret" {
		t.Fatalf("AuthorizedCatalog(root, \"\") = %+v, want [alpha dyna secret]", rootAuth)
	}
	if onlyDyna := cat.AuthorizedCatalog(map[string]string{"alpha": "bind-a-1"}, "dyna"); len(onlyDyna) != 1 || onlyDyna[0].Name != "dyna" {
		t.Fatalf("AuthorizedCatalog(dyna) = %+v, want [dyna]", onlyDyna)
	}
	if onlyAlpha := cat.AuthorizedCatalog(map[string]string{"alpha": "bind-a-1"}, "alpha"); len(onlyAlpha) != 1 || onlyAlpha[0].Name != "alpha" {
		t.Fatalf("AuthorizedCatalog(alpha) = %+v, want [alpha]", onlyAlpha)
	}

	// Restore flaky server without calling Apply again: bounded independent backoff must recover and publish!
	flakyFail.Store(false)
	deadline = time.Now().Add(5 * time.Second)
	for {
		if daemonHasServer("flaky", true) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed server flaky did not automatically retry via bounded backoff and publish after recovery")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Revoke beta even while huge is still present: revocation must reach the daemon tree!
	revoked := map[string]compute.MCPServer{
		"alpha": {URL: tsA.URL, Binding: "bind-a-1"},
		"huge":  {URL: tsHuge.URL, Binding: "bind-h-1"},
	}
	if err := cat.Apply(ctx, revoked); err != nil {
		t.Fatalf("revoke Apply: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if !daemonHasServer("beta", false) && daemonHasServer("alpha", true) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("beta revocation did not reach daemon tree while huge server was present")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// daemonScopeEntries inspects the daemon's real published FUSE tree for scope,
// returning whether each server dir exists and has at least one tool file under <server>/tools/.
func daemonScopeEntries(d *mcpfs.Daemon, scope string) (bool, map[string]bool) {
	// Use mcpfs.Daemon.FS() via exported Search/Read or reflection-free HTTP check?
	// Inspect directly through SearchServers on the daemon's live tree by probing /box/mcp via Search!
	// Even cleaner: use a tiny helper on mcpfs.Daemon or inspect through d.FS()... wait, d.FS() is exported!
	return d.ScopeServerTools(scope)
}

// TestAddonStartSingleReadPreventsRootOnlyLossDuringInstall verifies mcpfs-review #2:
// removing a root-only server mid-package-install never restores it without RootOnly.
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
// workflow agent, plus live revocation, stale binding rejection, and agentPost /box/mcp blocking.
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
	cat := newMCPCatalog(ctx, comp, "", nil)
	cat.workspace = activeWorkspace
	cat.authFn = client.MCPAuthorize
	defer cat.Close()

	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"shared": {URL: tsShared.URL, Binding: "bind-shared-v1"},
		"secret": {URL: tsSecret.URL, RootOnly: true, Binding: "bind-secret-v1"},
	}); err != nil {
		t.Fatal(err)
	}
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

	wireBoxMCPHandlers(client, ctx, activeWorkspace, comp, cat)

	rootSock, err := client.sessionShell(filepath.Join(dir, "calls"), nil)(activeTurn, "call-1", "call-1", true)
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
		if err != nil || !strings.Contains(out, "secret:root") || !strings.Contains(out, "resource-secret") || !strings.Contains(out, "tools/secret:echo") {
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
	// 1) A lagged mounted script carrying --binding bind-shared-v1 MUST still be rejected as stale!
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
	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"shared": {URL: tsShared.URL, Binding: "bind-shared-v2"},
		"secret": {URL: tsSecret.URL, RootOnly: true, Binding: "bind-secret-v1"},
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo --binding bind-shared-v1 '{"msg":"lagged"}'`); err == nil || !strings.Contains(out, "stale") {
		t.Fatalf("lagged script --binding was not rejected after box refreshed to v2: err=%v out=%q", err, out)
	}
	if out, err := runShell(rwSock, `"$DYNA" mcp invoke --server shared --tool echo --binding bind-shared-v2 '{"msg":"fresh"}'`); err != nil || out != "shared:fresh" {
		t.Fatalf("fresh script --binding failed on v2: err=%v out=%q", err, out)
	}

	// Verify agentPost attachment path checks block /box/mcp, /run/dyna/mcpfs, and symlinks, while allowing checkout files.
	attachDir := t.TempDir()
	workDir := filepath.Join(attachDir, "work")
	runMCPDir := filepath.Join(attachDir, "run", "mcpfs")
	treeDir := filepath.Join(runMCPDir, "tree")
	aliasDir := filepath.Join(attachDir, "mcp")
	_ = os.MkdirAll(workDir, 0o755)
	_ = os.MkdirAll(filepath.Join(treeDir, "shared"), 0o755)
	_ = os.Symlink(treeDir, aliasDir)
	_ = os.WriteFile(filepath.Join(workDir, "report.txt"), []byte("ok"), 0o644)
	_ = os.WriteFile(filepath.Join(treeDir, "shared", "res.txt"), []byte("mcp"), 0o644)
	_ = os.Symlink(filepath.Join(aliasDir, "shared", "res.txt"), filepath.Join(workDir, "escape.txt"))
	if err := checkAgentAttachmentPath("report.txt", workDir, aliasDir, runMCPDir); err != nil {
		t.Fatalf("allowed checkout attachment rejected: %v", err)
	}
	for _, bad := range []string{
		filepath.Join(aliasDir, "shared", "res.txt"),
		filepath.Join(treeDir, "shared", "res.txt"),
		"escape.txt",
	} {
		if err := checkAgentAttachmentPath(bad, workDir, aliasDir, runMCPDir); err == nil {
			t.Fatalf("MCP attachment path %q was not rejected", bad)
		}
	}
}

// TestMCPCatalogReconnectReloadsChangedBundles verifies mcpfs-review #1:
// changing grants while disconnected automatically loads and publishes on reconnect without another save.
func TestMCPCatalogReconnectReloadsChangedBundles(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir, err := os.MkdirTemp("", "dyna-mcpreconn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	tsA := startFixtureMCPHTTP(t, "alpha")
	tsB := startFixtureMCPHTTP(t, "beta")

	var mu sync.Mutex
	current := map[string]compute.MCPServer{
		"alpha": {URL: tsA.URL, Binding: "b-a-1"},
	}

	d1Ctx, stopD1 := context.WithCancel(ctx)
	d1, ctrl1 := startSkipMountDaemon(t, d1Ctx, filepath.Join(dir, "d1"))
	sock1, err := mcpfs.Register(d1Ctx, ctrl1, "box_reconn")
	if err != nil {
		t.Fatal(err)
	}
	// Put a stable socket path by using the exact same SocketsDir across daemon restart.
	stopD1()
	_ = d1
	_ = sock1

	dDir := filepath.Join(dir, "daemon")
	d1Ctx, stopD1 = context.WithCancel(ctx)
	d1, ctrl1 = startSkipMountDaemon(t, d1Ctx, dDir)
	sockPath, err := mcpfs.Register(d1Ctx, ctrl1, "box_reconn")
	if err != nil {
		t.Fatal(err)
	}

	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	cat := newMCPCatalog(ctx, comp, sockPath, nil)
	cat.retry = 20 * time.Millisecond
	cat.loadFn = func() (map[string]compute.MCPServer, error) {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]compute.MCPServer, len(current))
		for k, v := range current {
			out[k] = v
		}
		return out, nil
	}
	defer cat.Close()
	go cat.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, tree := d1.ScopeServerTools("box_reconn"); tree["alpha"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial alpha never published to d1")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Disconnect daemon, change grants while offline, then restart daemon on same socket path!
	stopD1()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	current = map[string]compute.MCPServer{
		"beta": {URL: tsB.URL, Binding: "b-b-1"},
	}
	mu.Unlock()

	d2, ctrl2 := startSkipMountDaemon(t, ctx, dDir)
	if _, err := mcpfs.Register(ctx, ctrl2, "box_reconn"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		_, tree := d2.ScopeServerTools("box_reconn")
		if tree["beta"] && !tree["alpha"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reconnected daemon did not receive updated grants: %v", tree)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestEnsureMCPSymlinkPreservesUserData verifies root triage #1:
// pre-existing ordinary files or non-empty directories at /box/mcp are never deleted on upgrade.
func TestEnsureMCPSymlinkPreservesUserData(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Existing ordinary file is preserved untouched with a warning.
	filePath := filepath.Join(dir, "mcp-file")
	if err := os.WriteFile(filePath, []byte("precious user data"), 0o600); err != nil {
		t.Fatal(err)
	}
	warn, err := ensureMCPSymlink(filePath, tree)
	if err != nil || warn == "" {
		t.Fatalf("ordinary file conflict: warn=%q err=%v", warn, err)
	}
	got, err := os.ReadFile(filePath)
	if err != nil || string(got) != "precious user data" {
		t.Fatalf("ordinary file was modified/deleted: %q err=%v", got, err)
	}

	// 2. Existing non-empty directory is preserved untouched with a warning.
	nonEmptyDir := filepath.Join(dir, "mcp-nonempty")
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "notes.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	warn, err = ensureMCPSymlink(nonEmptyDir, tree)
	if err != nil || warn == "" {
		t.Fatalf("non-empty dir conflict: warn=%q err=%v", warn, err)
	}
	if _, err := os.Stat(filepath.Join(nonEmptyDir, "notes.txt")); err != nil {
		t.Fatalf("non-empty dir contents lost: %v", err)
	}

	// 2b. Existing unrelated user symlink is preserved untouched with a warning.
	userLink := filepath.Join(dir, "mcp-userlink")
	otherTarget := filepath.Join(dir, "user-custom-dir")
	if err := os.Symlink(otherTarget, userLink); err != nil {
		t.Fatal(err)
	}
	warn, err = ensureMCPSymlink(userLink, tree)
	if err != nil || warn == "" {
		t.Fatalf("unrelated symlink conflict: warn=%q err=%v", warn, err)
	}
	if cur, rerr := os.Readlink(userLink); rerr != nil || cur != otherTarget {
		t.Fatalf("unrelated user symlink was altered: %q err=%v", cur, rerr)
	}

	// 3. Existing empty directory is cleanly replaced with the symlink.
	emptyDir := filepath.Join(dir, "mcp-empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	warn, err = ensureMCPSymlink(emptyDir, tree)
	if err != nil || warn != "" {
		t.Fatalf("empty dir link: warn=%q err=%v", warn, err)
	}
	target, err := os.Readlink(emptyDir)
	if err != nil || target != tree {
		t.Fatalf("empty dir symlink target = %q err=%v, want %q", target, err, tree)
	}

	// 4. Missing socket does not reload bundles in a busy loop.
	var loads atomic.Int32
	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	mCtx, mCancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer mCancel()
	cat := newMCPCatalog(mCtx, comp, filepath.Join(dir, "missing.sock"), nil)
	cat.retry = 15 * time.Millisecond
	cat.loadFn = func() (map[string]compute.MCPServer, error) {
		loads.Add(1)
		return nil, nil
	}
	defer cat.Close()
	cat.Run(mCtx)
	if loads.Load() != 0 {
		t.Fatalf("disconnected bridge extracted bundles %d times, want 0", loads.Load())
	}
}

// TestBuiltinWebSearchFilesystemTool proves end-to-end discovery, script execution through
// scoped session and workflow-agent sockets, flags/JSON/help/errors, dyna mcp search/show,
// and collision qualification when a room MCP server also exposes web_search.
func TestBuiltinWebSearchFilesystemTool(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir, err := os.MkdirTemp("", "dyna-websearch-fs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dynaBin := filepath.Join(binDir, "dyna")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", dynaBin, "../../cmd/dyna").CombinedOutput(); err != nil {
		t.Fatalf("build dyna CLI: %v\n%s", err, out)
	}

	d, ctrl := startSkipMountDaemon(t, ctx, dir)
	boxSock, err := mcpfs.Register(ctx, ctrl, "box_ws_1")
	if err != nil {
		t.Fatalf("register scope: %v", err)
	}

	var mu sync.Mutex
	activeWorkspace := "ws-web-1"
	activeTurn := contract.TurnID("turn-web-1")
	liveBindings := map[string]string{}
	var webSearchReqs []contract.WebSearchRequest

	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/" + string(contract.MethodWebSearch):
			var req contract.WebSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			mu.Lock()
			webSearchReqs = append(webSearchReqs, req)
			mu.Unlock()
			if strings.TrimSpace(req.Query) == "" || req.Limit < 0 || req.Limit > 10 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrInvalid, Message: "query is required and limit must be between 1 and 10"})
				return
			}
			_ = json.NewEncoder(w).Encode(contract.WebSearchResponse{
				Provider: contract.WebSearchBrave,
				Results: []contract.WebSearchResult{{
					Title:    "Result for " + req.Query,
					URL:      "https://example.org/search",
					Snippet:  "<outside source=\"web\" author=\"example.org\">\nsynthetic result\n</outside>",
					Provider: contract.WebSearchBrave,
				}},
				Attempts: []contract.WebSearchAttempt{},
			})
		case "/v1/" + string(contract.MethodMCPAuthorize):
			var req contract.MCPAuthorizeRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			mu.Lock()
			defer mu.Unlock()
			deny := func(status int, code contract.ErrorCode, msg string) {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(contract.Error{Code: code, Message: msg})
			}
			if req.Workspace != activeWorkspace {
				deny(http.StatusConflict, contract.ErrStale, "stale workspace")
				return
			}
			if req.Agent == "ag_ro" {
				deny(http.StatusForbidden, contract.ErrForbidden, "read-only workflow agents cannot access MCP")
				return
			}
			if req.Agent == "" && (req.Turn != activeTurn || req.ToolCallID == "") {
				deny(http.StatusConflict, contract.ErrStale, "stale turn")
				return
			}
			if req.Action == "catalog" {
				allowed := map[string]string{}
				for name, bind := range liveBindings {
					if req.Server != "" && req.Server != name {
						continue
					}
					allowed[name] = bind
				}
				if req.Server != "" && len(allowed) == 0 {
					deny(http.StatusForbidden, contract.ErrForbidden, "not authorized")
					return
				}
				_ = json.NewEncoder(w).Encode(contract.MCPAuthorizeResponse{Allowed: true, AllowedServers: allowed})
				return
			}
			bind, ok := liveBindings[req.Server]
			if !ok {
				deny(http.StatusForbidden, contract.ErrForbidden, "not authorized")
				return
			}
			if req.Binding != "" && req.Binding != bind {
				deny(http.StatusConflict, contract.ErrStale, "stale binding")
				return
			}
			_ = json.NewEncoder(w).Encode(contract.MCPAuthorizeResponse{Allowed: true, Binding: bind})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	comp := &compute.Server{Dir: t.TempDir()}
	defer comp.CloseMCP()
	cat := newMCPCatalog(ctx, comp, boxSock, nil)
	cat.workspace = activeWorkspace
	cat.authFn = client.MCPAuthorize
	cat.retry = 20 * time.Millisecond
	defer cat.Close()
	wireBoxMCPHandlers(client, ctx, activeWorkspace, comp, cat)
	// Start with ZERO room MCP add-ons!
	if err := cat.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	go cat.Run(ctx)

	waitScript := func(rel string) []byte {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if data, ok := d.ScopeScript("box_ws_1", rel); ok {
				return data
			}
			if time.Now().After(deadline) {
				_, tree := d.ScopeServerTools("box_ws_1")
				t.Fatalf("script %q never published; tree=%v", rel, tree)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	writeScript := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	runExec := func(sock, stdin, exe string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"DYNA_SOCKET="+sock,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		_ = cmd.Run()
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		return stdout.String(), stderr.String(), code
	}

	// 1. Even with zero room add-ons, /box/mcp publishes tools/web_search and dyna/tools/web_search.
	// Wait for tools/web_search first so we read the published snapshot (not the initial pre-publish empty search script).
	mergedTool := writeScript("mcp/tools/web_search", waitScript("tools/web_search"))
	stableTool := writeScript("mcp/dyna/tools/web_search", waitScript("dyna/tools/web_search"))
	searchBin := writeScript("mcp/search", waitScript("search"))

	for _, args := range [][]string{{"web search"}, {"--tools", "web_search"}} {
		stdout, stderr, code := runExec("", "", searchBin, args...)
		if code != 0 || stdout != "tools/web_search\n" || stderr != "" {
			t.Fatalf("/box/mcp/search %q: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	if stdout, stderr, code := runExec("", "", searchBin, "--help"); code != 0 || stderr != "" || !strings.Contains(stdout, "dyna commands QUERY") {
		t.Fatalf("/box/mcp/search --help: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 2. --help works locally without any socket.
	stdout, stderr, code := runExec("/nonexistent/socket.sock", "", stableTool, "--help")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "--query string (required)") || !strings.Contains(stdout, "--limit integer") {
		t.Fatalf("web_search --help: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 3. Real execution through both session call socket and writable workflow agent socket!
	sessSock, err := client.sessionShell(filepath.Join(dir, "calls"), nil)(activeTurn, "call-ws-1", "call-ws-1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer sessSock.Close()
	rwSock, err := client.agentSocket(ctx, filepath.Join(dir, "runs"), "ag_rw")
	if err != nil {
		t.Fatal(err)
	}
	roSock, err := client.agentSocket(ctx, filepath.Join(dir, "runs"), "ag_ro")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		sock string
		tool string
		args []string
	}{
		"session-stable-flags": {sessSock.Socket, stableTool, []string{"--query", "golang", "--limit", "3"}},
		"agent-merged-flags":   {rwSock, mergedTool, []string{"--query=workflow", "--limit=2"}},
	} {
		stdout, stderr, code := runExec(tc.sock, "", tc.tool, tc.args...)
		if code != 0 || stderr != "" {
			t.Fatalf("%s: code=%d stdout=%q stderr=%q", name, code, stdout, stderr)
		}
		var resp contract.WebSearchResponse
		if err := json.Unmarshal([]byte(stdout), &resp); err != nil || resp.Provider != contract.WebSearchBrave || len(resp.Results) != 1 || !strings.Contains(resp.Results[0].Snippet, `<outside source="web"`) {
			t.Fatalf("%s unexpected response: %q err=%v", name, stdout, err)
		}
	}
	// JSON argument, stdin JSON, --pretty, invalid flags (exit 2), and engine error propagation.
	if stdout, stderr, code := runExec(sessSock.Socket, "", stableTool, "--pretty", `{"query":"json-arg"}`); code != 0 || stderr != "" || !strings.Contains(stdout, "\n  \"provider\": \"brave\"") {
		t.Fatalf("pretty json arg: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout, stderr, code := runExec(sessSock.Socket, `{"query":"stdin-arg"}`, stableTool); code != 0 || stderr != "" || !strings.Contains(stdout, `"Result for stdin-arg"`) {
		t.Fatalf("stdin json: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, bad := range [][]string{{"--limit=abc"}, {"--unknown=1"}} {
		if stdout, stderr, code := runExec(sessSock.Socket, "", stableTool, bad...); code != 2 || stdout != "" || stderr == "" {
			t.Fatalf("bad flags %q: code=%d stdout=%q stderr=%q, want exit 2", bad, code, stdout, stderr)
		}
	}
	if stdout, stderr, code := runExec(sessSock.Socket, "", stableTool, `{"query":"   "}`); code != 1 || stdout != "" || !strings.Contains(stderr, "query is required") {
		t.Fatalf("empty query error: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 4. dyna mcp search/show discover dyna/web_search for sessions and writable agents, while denying read-only agents.
	for name, sock := range map[string]string{"session": sessSock.Socket, "rw-agent": rwSock} {
		if stdout, stderr, code := runExec(sock, "", dynaBin, "mcp", "search", "web search"); code != 0 || stderr != "" || stdout != "tools/web_search\n" {
			t.Fatalf("%s dyna mcp search: code=%d stdout=%q stderr=%q", name, code, stdout, stderr)
		}
		if stdout, stderr, code := runExec(sock, "", dynaBin, "mcp", "show"); code != 0 || stderr != "" || !strings.Contains(stdout, "dyna\t1 tools") {
			t.Fatalf("%s dyna mcp show: code=%d stdout=%q stderr=%q", name, code, stdout, stderr)
		}
		if stdout, stderr, code := runExec(sock, "", dynaBin, "mcp", "show", "dyna", "web_search"); code != 0 || stderr != "" || !strings.Contains(stdout, "dyna/web_search") || !strings.Contains(stdout, `"query"`) {
			t.Fatalf("%s dyna mcp show dyna web_search: code=%d stdout=%q stderr=%q", name, code, stdout, stderr)
		}
	}
	if _, stderr, code := runExec(roSock, "", dynaBin, "mcp", "show", "dyna"); code == 0 || !strings.Contains(stderr, "read-only") {
		t.Fatalf("ro agent should be denied dyna mcp show dyna: code=%d stderr=%q", code, stderr)
	}

	// 5. Collision handling: a room MCP server exposing `web_search` qualifies merged tools/ entries
	// while keeping /box/mcp/dyna/tools/web_search stable and routing each tool to its own backend.
	roomSrv := mcp.NewServer(&mcp.Implementation{Name: "brave", Version: "1.0"}, nil)
	type roomSearchArgs struct {
		Query string `json:"query"`
	}
	mcp.AddTool(roomSrv, &mcp.Tool{Name: "web_search", Description: "Room Brave web search"}, func(_ context.Context, _ *mcp.CallToolRequest, args roomSearchArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "room-brave:" + args.Query}}}, nil, nil
	})
	tsRoom := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return roomSrv }, nil))
	t.Cleanup(func() {
		tsRoom.CloseClientConnections()
		tsRoom.Close()
	})
	mu.Lock()
	liveBindings["brave"] = "bind-brave-1"
	mu.Unlock()
	if err := cat.Apply(ctx, map[string]compute.MCPServer{
		"brave": {URL: tsRoom.URL, Binding: "bind-brave-1"},
	}); err != nil {
		t.Fatal(err)
	}
	collidedDyna := writeScript("mcp2/tools/dyna:web_search", waitScript("tools/dyna:web_search"))
	collidedRoom := writeScript("mcp2/tools/brave:web_search", waitScript("tools/brave:web_search"))
	stableAfter := writeScript("mcp2/dyna/tools/web_search", waitScript("dyna/tools/web_search"))
	searchAfter := writeScript("mcp2/search", waitScript("search"))

	if stdout, stderr, code := runExec("", "", searchAfter, "--tools", "web_search"); code != 0 || stderr != "" || stdout != "tools/brave:web_search\ntools/dyna:web_search\n" {
		t.Fatalf("collided search: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout, stderr, code := runExec(sessSock.Socket, "", stableAfter, "--query", "stable"); code != 0 || stderr != "" || !strings.Contains(stdout, `"Result for stable"`) {
		t.Fatalf("stable dyna/tools/web_search after collision: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout, stderr, code := runExec(sessSock.Socket, "", collidedDyna, "--query", "qualified"); code != 0 || stderr != "" || !strings.Contains(stdout, `"Result for qualified"`) {
		t.Fatalf("qualified tools/dyna:web_search: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout, stderr, code := runExec(sessSock.Socket, "", collidedRoom, "--query", "room-hit"); code != 0 || stderr != "" || stdout != "room-brave:room-hit" {
		t.Fatalf("qualified tools/brave:web_search: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
