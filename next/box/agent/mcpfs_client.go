package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcpfs"
	"github.com/resident-labs/dyna/contract"
)

const (
	// mcpDiscoverTimeout bounds a single room MCP server's catalog discovery so one
	// unresponsive server never blocks healthy peers or box startup.
	mcpDiscoverTimeout = 30 * time.Second
	// mcpReconnectDelay is the backoff when reconnecting to the host dyna-mcpfs daemon socket
	// or retrying a failed catalog publication.
	mcpReconnectDelay = time.Second
	// maxSingleServerCatalogBytes isolates an oversized single server catalog so it cannot
	// push the combined upload over the daemon's 8 MiB limit and suppress healthy peers.
	maxSingleServerCatalogBytes = 4 << 20
	// maxCombinedCatalogBytes stays safely below the daemon's 8 MiB catalog limit.
	maxCombinedCatalogBytes = 7 << 20
)

// readMCPAddons loads only the enabled MCP server entries from the box's mounted add-on bundles
// in precedence order (global then room; root-addons are mounted only in root boxes),
// preserving RootOnly and the engine-owned durable Binding incarnation ID.
func readMCPAddons(bundles []string) (map[string]compute.MCPServer, error) {
	work, err := os.MkdirTemp("", ".dyna-mcp-addons-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	chosen := map[string]contract.Addon{}
	var errs []error
	for i, path := range bundles {
		dir := filepath.Join(work, strconv.Itoa(i))
		items, err := readBundle(path, dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		for _, item := range items {
			if item.Kind == contract.AddonMCP {
				chosen[item.Name] = item
			}
		}
	}
	servers := make(map[string]compute.MCPServer, len(chosen))
	for name, item := range chosen {
		if item.Disabled {
			continue
		}
		binding := item.Binding
		if binding == "" {
			binding = contract.MCPConfigHash(item.URL, item.Command, item.Args, item.RootOnly)
		}
		servers[name] = compute.MCPServer{
			URL:      item.URL,
			Command:  item.Command,
			Args:     slices.Clone(item.Args),
			RootOnly: item.RootOnly,
			Binding:  binding,
		}
	}
	return servers, errors.Join(errs...)
}

type boundMCPServer struct {
	binding     string
	rootOnly    bool
	discovered  bool
	discovering bool
	cancel      context.CancelFunc
}

// mcpCatalog manages box-local room MCP server discovery, live refresh, engine-owned durable
// binding identities, serialized freshest-snapshot publication of the SHARED-ONLY /box/mcp
// view (never putting root-only servers onto /box/mcp), and scoped catalog reads for root CLI.
type mcpCatalog struct {
	boxCtx    context.Context
	compute   *compute.Server
	client    *mcpfs.BoxClient
	bundles   []string
	loadFn    func() (map[string]compute.MCPServer, error)
	authFn    func(ctx context.Context, req contract.MCPAuthorizeRequest) (contract.MCPAuthorizeResponse, *contract.Error)
	workspace string
	discover  time.Duration
	retry     time.Duration
	notice    func(string)

	// refreshMu serializes Refresh/Apply so concurrent refreshes never update compute.Server
	// and catalog state out of order.
	refreshMu sync.Mutex

	mu          sync.Mutex
	bindings    map[string]*boundMCPServer
	catalogs    map[string]mcpfs.Server
	oversized   map[string]bool
	stopped     bool
	publishWake chan struct{}
	publishDone chan struct{}
	pubOnce     sync.Once
}

func newMCPCatalog(boxCtx context.Context, srv *compute.Server, socketPath string, bundles []string) *mcpCatalog {
	var client *mcpfs.BoxClient
	if socketPath != "" {
		client = mcpfs.NewBoxClient(socketPath)
	}
	return &mcpCatalog{
		boxCtx:      boxCtx,
		compute:     srv,
		client:      client,
		bundles:     slices.Clone(bundles),
		discover:    mcpDiscoverTimeout,
		retry:       mcpReconnectDelay,
		bindings:    map[string]*boundMCPServer{},
		catalogs:    map[string]mcpfs.Server{},
		oversized:   map[string]bool{},
		publishWake: make(chan struct{}, 1),
		publishDone: make(chan struct{}),
	}
}

// Refresh reloads the authorized room MCP server definitions from mounted add-on bundles,
// updates compute.Server live, retries any failed discovery, and wakes serialized publication.
func (m *mcpCatalog) Refresh(ctx context.Context) error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	var servers map[string]compute.MCPServer
	var err error
	if m.loadFn != nil {
		servers, err = m.loadFn()
	} else {
		servers, err = readMCPAddons(m.bundles)
	}
	if err != nil {
		log.Printf("mcpfs refresh read bundles: %v", err)
	}
	return m.applyLocked(ctx, servers)
}

// Apply transitions the box to the exact authorized server map. Unchanged servers with
// successful discovery retain their engine-owned Binding and cached catalog; servers whose
// discovery previously failed are retried; removed or re-bound servers cancel in-flight
// discovery and update cleanly.
func (m *mcpCatalog) Apply(ctx context.Context, servers map[string]compute.MCPServer) error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	return m.applyLocked(ctx, servers)
}

func (m *mcpCatalog) applyLocked(ctx context.Context, servers map[string]compute.MCPServer) error {
	normalized := make(map[string]compute.MCPServer, len(servers))
	for name, cfg := range servers {
		if cfg.Binding == "" {
			cfg.Binding = contract.MCPConfigHash(cfg.URL, cfg.Command, cfg.Args, cfg.RootOnly)
		}
		normalized[name] = cfg
	}
	m.compute.SetMCP(normalized)

	type toDiscover struct {
		name    string
		binding string
		ctx     context.Context
	}
	var start []toDiscover
	var cancels []context.CancelFunc

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return nil
	}
	for name, cfg := range normalized {
		prev := m.bindings[name]
		if prev != nil && prev.binding == cfg.Binding && prev.rootOnly == cfg.RootOnly {
			// Same durable binding: skip only if already discovered or currently discovering.
			// Retry automatically if the previous discovery attempt failed!
			if prev.discovered || prev.discovering {
				continue
			}
		} else if prev != nil && prev.cancel != nil {
			cancels = append(cancels, prev.cancel)
		}
		dctx, cancel := context.WithCancel(m.boxCtx)
		m.bindings[name] = &boundMCPServer{
			binding:     cfg.Binding,
			rootOnly:    cfg.RootOnly,
			discovering: true,
			cancel:      cancel,
		}
		if prev == nil || prev.binding != cfg.Binding {
			delete(m.oversized, name)
			m.catalogs[name] = mcpfs.Server{Binding: cfg.Binding, Name: name}
		}
		start = append(start, toDiscover{name: name, binding: cfg.Binding, ctx: dctx})
	}
	for name, prev := range m.bindings {
		if _, ok := normalized[name]; ok {
			continue
		}
		if prev.cancel != nil {
			cancels = append(cancels, prev.cancel)
		}
		delete(m.bindings, name)
		delete(m.catalogs, name)
		delete(m.oversized, name)
	}
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, d := range start {
		go m.discoverOne(d.ctx, d.name, d.binding)
	}
	m.wakePublish()
	return nil
}

func (m *mcpCatalog) discoverOne(ctx context.Context, name, binding string) {
	backoff := m.retry
	if backoff <= 0 {
		backoff = mcpReconnectDelay
	}
	const maxDiscoverBackoff = 30 * time.Second
	for {
		dctx, cancel := context.WithTimeout(ctx, m.discover)
		discovered, err := m.compute.DiscoverServer(dctx, m.boxCtx, name, binding)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("mcpfs discover %s (retrying in %s): %v", name, backoff, err)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, maxDiscoverBackoff)
			continue
		}
		m.mu.Lock()
		cur := m.bindings[name]
		if m.stopped || cur == nil || cur.binding != binding {
			m.mu.Unlock()
			return
		}
		cur.discovering = false
		if raw, merr := json.Marshal(discovered); merr == nil && len(raw) > maxSingleServerCatalogBytes {
			m.oversized[name] = true
			m.catalogs[name] = mcpfs.Server{Binding: binding, Name: name}
			cur.discovered = true
			m.mu.Unlock()
			msg := fmt.Sprintf("MCP server %s catalog (%d bytes) exceeds per-server limit and was omitted from /box/mcp", name, len(raw))
			log.Print(msg)
			if m.notice != nil {
				m.notice(msg)
			}
			m.wakePublish()
			return
		}
		delete(m.oversized, name)
		m.catalogs[name] = discovered
		cur.discovered = true
		m.mu.Unlock()
		m.wakePublish()
		return
	}
}

// roomToolNames lists the room's own tools as /box/mcp/tools names them, sorted. Dyna's built-in ones are in the prompt already.
func (m *mcpCatalog) roomToolNames() []string {
	m.mu.Lock()
	servers := m.snapshotSharedLocked()
	m.mu.Unlock()
	count := map[string]int{}
	for _, srv := range servers {
		for _, tool := range srv.Tools {
			count[tool.Name]++
		}
	}
	var names []string
	for _, srv := range servers {
		if srv.Name == BuiltinMCPServer {
			continue
		}
		for _, tool := range srv.Tools {
			name := tool.Name
			if count[name] > 1 {
				name = srv.Name + ":" + name
			}
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// snapshotSharedLocked builds the SHARED-ONLY (non-root-only) catalog snapshot for /box/mcp,
// always including Dyna's built-in server alongside shared room MCP servers.
// Root-only servers NEVER appear on /box/mcp; oversized servers are isolated so healthy peers
// and revocations always publish cleanly under the daemon's 8 MiB bound.
func (m *mcpCatalog) snapshotSharedLocked() []mcpfs.Server {
	builtin := BuiltinMCPServerCatalog()
	builtinRaw, _ := json.Marshal(builtin)
	out := make([]mcpfs.Server, 0, len(m.catalogs)+1)
	out = append(out, builtin)
	total := 2 + len(builtinRaw) + 1 // "[]" + builtin entry
	for _, name := range slices.Sorted(maps.Keys(m.catalogs)) {
		if name == BuiltinMCPServer {
			continue
		}
		b := m.bindings[name]
		if b == nil || b.rootOnly || m.oversized[name] {
			continue
		}
		srv := m.catalogs[name]
		raw, err := json.Marshal(srv)
		if err != nil {
			continue
		}
		if len(raw) > maxSingleServerCatalogBytes || total+len(raw)+1 > maxCombinedCatalogBytes {
			log.Printf("mcpfs publish: omitting oversized server %s (%d bytes) to preserve healthy peers", name, len(raw))
			continue
		}
		total += len(raw) + 1
		out = append(out, srv)
	}
	slices.SortFunc(out, func(a, b mcpfs.Server) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// AuthorizedCatalog returns Dyna's built-in server (when server is "" or "dyna") plus
// discovered room mcpfs.Server snapshots filtered strictly to the engine-authorized
// map[serverName]binding (including root-only servers for root sessions!).
func (m *mcpCatalog) AuthorizedCatalog(allowed map[string]string, server string) []mcpfs.Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	if server == BuiltinMCPServer {
		return []mcpfs.Server{BuiltinMCPServerCatalog()}
	}
	out := make([]mcpfs.Server, 0, len(allowed)+1)
	if server == "" {
		out = append(out, BuiltinMCPServerCatalog())
	}
	for name, wantBinding := range allowed {
		if name == BuiltinMCPServer {
			continue
		}
		b := m.bindings[name]
		if b == nil || (wantBinding != "" && b.binding != wantBinding) {
			continue
		}
		if cat, ok := m.catalogs[name]; ok {
			out = append(out, cat)
		}
	}
	slices.SortFunc(out, func(a, b mcpfs.Server) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func (m *mcpCatalog) wakePublish() {
	select {
	case m.publishWake <- struct{}{}:
	default:
	}
}

func (m *mcpCatalog) publishLoop(ctx context.Context) {
	defer close(m.publishDone)
	if m.client == nil {
		return
	}
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	stopTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
			retryCh = nil
		}
	}
	defer stopTimer()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.publishWake:
			stopTimer()
		case <-retryCh:
			stopTimer()
		}
		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			return
		}
		snapshot := m.snapshotSharedLocked()
		m.mu.Unlock()
		if err := m.client.ReplaceCatalog(ctx, snapshot); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, os.ErrNotExist) {
				log.Printf("mcpfs catalog publish retry scheduled: %v", err)
			}
			retryTimer = time.NewTimer(m.retry)
			retryCh = retryTimer.C
		}
	}
}

// Run starts the serialized catalog publisher and keeps the lazy resource bridge connected to
// /run/dyna/mcpfs/mcpfs.sock. Bundles are reloaded ONLY after a successful bridge connect/reconnect,
// never on failed dial loops. If a previously-connected host daemon disconnects and cannot be
// reached again, it notifies the session once that /box/mcp requires a box refresh/recreate.
func (m *mcpCatalog) Run(ctx context.Context) {
	if m.client == nil {
		return
	}
	m.pubOnce.Do(func() { go m.publishLoop(ctx) })
	everConnected := false
	notifiedDrop := false
	for {
		if ctx.Err() != nil {
			return
		}
		onConnect := func() {
			everConnected = true
			if len(m.bundles) > 0 || m.loadFn != nil {
				go func() { _ = m.Refresh(ctx) }()
			} else {
				m.wakePublish()
			}
		}
		err := m.client.ServeResourcesWithBinding(ctx, onConnect, func(rctx context.Context, server, catalogBinding, uri string) ([]byte, error) {
			srv, ok := m.compute.GetMCP(server)
			if !ok || srv.RootOnly {
				return nil, os.ErrPermission
			}
			// Preserve the catalog's recorded incarnation binding when present so a lagged
			// FUSE read never authorizes against a replacement server of the same name.
			reqBinding := catalogBinding
			if reqBinding == "" {
				reqBinding = srv.Binding
			}
			wantBinding := reqBinding
			if m.authFn != nil {
				auth, problem := m.authFn(rctx, contract.MCPAuthorizeRequest{
					Workspace:  m.workspace,
					SharedOnly: true,
					Action:     "read",
					Server:     server,
					URI:        uri,
					Binding:    reqBinding,
				})
				if problem != nil || !auth.Allowed {
					if problem != nil {
						return nil, errors.New(problem.Message)
					}
					return nil, os.ErrPermission
				}
				wantBinding = auth.Binding
			}
			return m.compute.ReadResource(rctx, m.boxCtx, server, uri, false, wantBinding)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("mcpfs resource bridge: %v", err)
		}
		if everConnected && !notifiedDrop {
			notifiedDrop = true
			msg := "The host /box/mcp daemon disconnected; refresh or recreate this box to restore /box/mcp."
			log.Print(msg)
			if m.notice != nil {
				m.notice(msg)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.retry):
		}
	}
}

// Close stops all in-flight discovery goroutines and marks the catalog closed.
func (m *mcpCatalog) Close() {
	m.mu.Lock()
	m.stopped = true
	cancels := make([]context.CancelFunc, 0, len(m.bindings))
	for _, b := range m.bindings {
		if b.cancel != nil {
			cancels = append(cancels, b.cancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Check the actual workspace commands on connection and recovery. A different binary
// elsewhere on disk cannot make a shell without these commands usable.
func verifyComputeCoreCLIs(ctx context.Context) error {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(probe, "dyna", "mcp", "--help").CombinedOutput(); err != nil || !bytes.Contains(out, []byte("invoke")) {
		return errors.New("dyna mcp --help failed or lacks invoke; refresh the box with the current Dyna binaries")
	}
	if out, err := exec.CommandContext(probe, "gh", "--version").CombinedOutput(); err != nil || !bytes.Contains(out, []byte("gh version")) {
		return errors.New("gh --version failed; refresh the box with the stock GitHub CLI on PATH")
	}
	return nil
}

// Each channel opening verifies that the current mount still serves the workspace.
func probeComputeCoreReady(homeDir, runDir string, mounted func(string, string) bool) error {
	mcpfsDir := filepath.Join(runDir, "mcpfs")
	sockInfo, err := os.Stat(filepath.Join(mcpfsDir, mcpfs.SocketName))
	if err != nil || sockInfo.Mode()&os.ModeSocket == 0 {
		return errors.New("missing /run/dyna/mcpfs/mcpfs.sock; check the host mcpfs service and refresh the box")
	}
	mcpLink := filepath.Join(homeDir, "mcp")
	expectedTarget := filepath.Join(mcpfsDir, "tree")
	if target, err := os.Readlink(mcpLink); err != nil || target != expectedTarget {
		return errors.New("/box/mcp is not linked to /run/dyna/mcpfs/tree; check the host mcpfs mount and refresh the box")
	}
	if !mounted(mcpfsDir, expectedTarget) {
		return errors.New("/box/mcp is not a live read-only FUSE mount; check the host mcpfs service and refresh the box")
	}
	searchPath := filepath.Join(mcpLink, "search")
	if info, err := os.Stat(searchPath); err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return errors.New("missing executable /box/mcp/search; refresh the box")
	}
	f, err := os.Open(searchPath)
	if err != nil {
		return fmt.Errorf("read /box/mcp/search: %w", err)
	}
	defer f.Close()
	header := make([]byte, 256)
	n, _ := f.Read(header)
	if !bytes.HasPrefix(header[:n], []byte("#!/bin/bash\nexec ")) || !bytes.Contains(header[:n], []byte("search --index")) {
		return errors.New("invalid /box/mcp/search; refresh the box")
	}
	return nil
}

// ensureMCPSymlink links linkPath (e.g. /box/mcp) to targetPath (/run/dyna/mcpfs/tree) when
// targetPath is mounted, preserving any pre-existing ordinary file or non-empty directory at
// linkPath so upgrades never delete user data. Returns an optional notice when a conflict is preserved.
func ensureMCPSymlink(linkPath, targetPath string) (string, error) {
	targetInfo, targetErr := os.Stat(targetPath)
	targetReady := targetErr == nil && targetInfo.IsDir()

	existing, err := os.Lstat(linkPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if !targetReady {
		if err == nil && existing.Mode()&os.ModeSymlink != 0 {
			if cur, rerr := os.Readlink(linkPath); rerr == nil && cur == targetPath {
				_ = os.Remove(linkPath)
			}
		}
		return "", nil
	}
	if err == nil {
		switch {
		case existing.Mode()&os.ModeSymlink != 0:
			if cur, rerr := os.Readlink(linkPath); rerr == nil && cur == targetPath {
				return "", nil
			}
			return fmt.Sprintf("preserved existing symlink %s; /box/mcp link skipped (move it aside and refresh to enable /box/mcp)", linkPath), nil
		case existing.IsDir():
			entries, derr := os.ReadDir(linkPath)
			if derr != nil {
				return "", derr
			}
			if len(entries) > 0 {
				return fmt.Sprintf("preserved existing non-empty directory %s; /box/mcp link skipped (move it aside and refresh to enable /box/mcp)", linkPath), nil
			}
			if rerr := os.Remove(linkPath); rerr != nil {
				return "", rerr
			}
		default:
			return fmt.Sprintf("preserved existing file %s; /box/mcp link skipped (move it aside and refresh to enable /box/mcp)", linkPath), nil
		}
	}
	return "", os.Symlink(targetPath, linkPath)
}

// checkAgentAttachmentPath rejects workflow agent file attachments that resolve into
// either the public /box/mcp alias or the resolved /run/dyna/mcpfs recursive-bind root,
// while permitting normal files inside the agent's checkout.
func checkAgentAttachmentPath(path, dir, mcpMount, mcpRunDir string) error {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	if mcpMount == "" {
		mcpMount = "/box/mcp"
	}
	if mcpRunDir == "" {
		mcpRunDir = "/run/dyna/mcpfs"
	}
	roots := []string{filepath.Clean(mcpMount), compute.ResolvePathBestEffort(mcpMount), filepath.Clean(mcpRunDir), compute.ResolvePathBestEffort(mcpRunDir)}
	cleaned := filepath.Clean(path)
	resolved := compute.ResolvePathBestEffort(path)
	for _, root := range roots {
		for _, cand := range []string{cleaned, resolved} {
			if cand == root || strings.HasPrefix(cand, root+string(filepath.Separator)) {
				return fmt.Errorf("workflow agent attachments cannot read %s", root)
			}
		}
	}
	return nil
}

// wireBoxMCPHandlers binds Client's box-local /v1/mcp.{invoke,read,catalog} endpoints
// to live engine authorization (client.MCPAuthorize) and box-local computeCalls / mcpCat.
func wireBoxMCPHandlers(client *Client, boxCtx context.Context, workspace string, computeCalls *compute.Server, mcpCat *mcpCatalog) {
	client.workspace = workspace
	client.mcpInvoke = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPInvokeRequest) (contract.MCPInvokeResponse, *contract.Error) {
		// Preserve an explicit binding carried by a mounted /box/mcp tool script so a lagged
		// script cannot silently authorize against a replacement server; fill locally for direct CLI calls.
		if req.Binding != "" {
			authReq.Binding = req.Binding
		} else if srv, ok := computeCalls.GetMCP(req.Server); ok {
			authReq.Binding = srv.Binding
		}
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPInvokeResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP invocation denied"}
		}
		return computeCalls.CallTool(rctx, boxCtx, req.Server, req.Tool, req.Arguments, auth.RootOnly, auth.Binding)
	}
	client.mcpRead = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPReadRequest) (contract.MCPReadResponse, *contract.Error) {
		if srv, ok := computeCalls.GetMCP(req.Server); ok {
			authReq.Binding = srv.Binding
		}
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPReadResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP resource read denied"}
		}
		data, rerr := computeCalls.ReadResource(rctx, boxCtx, req.Server, req.URI, auth.RootOnly, auth.Binding)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: rerr.Error()}
			}
			if errors.Is(rerr, os.ErrPermission) {
				return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: rerr.Error()}
			}
			return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: rerr.Error()}
		}
		return contract.MCPReadResponse{Data: data}, nil
	}
	client.mcpCatalog = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPCatalogRequest) (contract.MCPCatalogResponse, *contract.Error) {
		if req.Server == BuiltinMCPServer {
			// Still authorize workspace, turn, and non-read-only agent scope with the engine
			// without requiring a room add-on grant for the built-in server.
			authReq.Server = ""
		}
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPCatalogResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPCatalogResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP catalog access denied"}
		}
		servers := mcpCat.AuthorizedCatalog(auth.AllowedServers, req.Server)
		raw, merr := json.Marshal(servers)
		if merr != nil {
			return contract.MCPCatalogResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: merr.Error()}
		}
		return contract.MCPCatalogResponse{Servers: raw}, nil
	}
}

// MCPAuthorize asks the engine to authorize and audit one box-local MCP operation
// against live session/agent state, current workspace, live addon grants, and durable Binding.
func (c *Client) MCPAuthorize(ctx context.Context, req contract.MCPAuthorizeRequest) (contract.MCPAuthorizeResponse, *contract.Error) {
	body, err := json.Marshal(req)
	if err != nil {
		return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
	}
	data, problem := c.forward(ctx, contract.MethodMCPAuthorize, body)
	if problem != nil {
		return contract.MCPAuthorizeResponse{}, problem
	}
	var resp contract.MCPAuthorizeResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
	}
	return resp, nil
}

func mcpProblemStatus(problem *contract.Error) int {
	if problem == nil {
		return http.StatusOK
	}
	switch problem.Code {
	case contract.ErrInvalid:
		return http.StatusBadRequest
	case contract.ErrForbidden:
		return http.StatusForbidden
	case contract.ErrNotFound:
		return http.StatusNotFound
	case contract.ErrStale, contract.ErrConflict:
		return http.StatusConflict
	default:
		return http.StatusBadGateway
	}
}

func (c *Client) handleBoxMCP(w http.ResponseWriter, r *http.Request, refuse func(http.ResponseWriter, int, *contract.Error), authBase contract.MCPAuthorizeRequest) {
	body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
	if err != nil {
		refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
		return
	}
	switch r.URL.Path {
	case contract.MCPInvokePath:
		if c.mcpInvoke == nil {
			refuse(w, http.StatusServiceUnavailable, &contract.Error{Code: contract.ErrUnavailable, Message: "room MCP servers are not configured in this box"})
			return
		}
		var req contract.MCPInvokeRequest
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
			return
		}
		authReq := authBase
		authReq.Action = "invoke"
		authReq.Server = req.Server
		authReq.Tool = req.Tool
		resp, problem := c.mcpInvoke(r.Context(), authReq, req)
		if problem != nil {
			refuse(w, mcpProblemStatus(problem), problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case contract.MCPReadPath:
		if c.mcpRead == nil {
			refuse(w, http.StatusServiceUnavailable, &contract.Error{Code: contract.ErrUnavailable, Message: "room MCP servers are not configured in this box"})
			return
		}
		var req contract.MCPReadRequest
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
			return
		}
		authReq := authBase
		authReq.Action = "read"
		authReq.Server = req.Server
		authReq.URI = req.URI
		resp, problem := c.mcpRead(r.Context(), authReq, req)
		if problem != nil {
			refuse(w, mcpProblemStatus(problem), problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case contract.MCPCatalogPath:
		if c.mcpCatalog == nil {
			refuse(w, http.StatusServiceUnavailable, &contract.Error{Code: contract.ErrUnavailable, Message: "room MCP servers are not configured in this box"})
			return
		}
		var req contract.MCPCatalogRequest
		if len(bytes.TrimSpace(body)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
		}
		authReq := authBase
		authReq.Action = "catalog"
		authReq.Server = req.Server
		resp, problem := c.mcpCatalog(r.Context(), authReq, req)
		if problem != nil {
			refuse(w, mcpProblemStatus(problem), problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	default:
		refuse(w, http.StatusNotFound, &contract.Error{Code: contract.ErrNotFound, Message: "unknown mcp path"})
	}
}
