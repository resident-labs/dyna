package agent

import (
	"bytes"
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
	dctx, cancel := context.WithTimeout(ctx, m.discover)
	defer cancel()
	discovered, err := m.compute.DiscoverServer(dctx, m.boxCtx, name, binding)
	m.mu.Lock()
	cur := m.bindings[name]
	if m.stopped || cur == nil || cur.binding != binding {
		m.mu.Unlock()
		return
	}
	cur.discovering = false
	if err != nil {
		m.mu.Unlock()
		if ctx.Err() == nil {
			log.Printf("mcpfs discover %s: %v", name, err)
		}
		return
	}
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
}

// snapshotSharedLocked builds the SHARED-ONLY (non-root-only) catalog snapshot for /box/mcp.
// Root-only servers NEVER appear on /box/mcp; oversized servers are isolated so healthy peers
// and revocations always publish cleanly under the daemon's 8 MiB bound.
func (m *mcpCatalog) snapshotSharedLocked() []mcpfs.Server {
	names := slices.Sorted(maps.Keys(m.catalogs))
	out := make([]mcpfs.Server, 0, len(names))
	total := 2 // "[]"
	for _, name := range names {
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
	return out
}

// AuthorizedCatalog returns the discovered mcpfs.Server snapshots filtered strictly to the
// engine-authorized map[serverName]binding (including root-only servers for root sessions!).
func (m *mcpCatalog) AuthorizedCatalog(allowed map[string]string) []mcpfs.Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := slices.Sorted(maps.Keys(allowed))
	out := make([]mcpfs.Server, 0, len(names))
	for _, name := range names {
		wantBinding := allowed[name]
		b := m.bindings[name]
		if b == nil || (wantBinding != "" && b.binding != wantBinding) {
			continue
		}
		if cat, ok := m.catalogs[name]; ok {
			out = append(out, cat)
		}
	}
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
// /run/dyna/mcpfs/mcpfs.sock. On every connect/reconnect, it reloads bundles and republishes
// the freshest shared-only catalog snapshot.
func (m *mcpCatalog) Run(ctx context.Context) {
	if m.client == nil {
		return
	}
	m.pubOnce.Do(func() { go m.publishLoop(ctx) })
	for {
		if ctx.Err() != nil {
			return
		}
		if len(m.bundles) > 0 || m.loadFn != nil {
			_ = m.Refresh(ctx)
		} else {
			m.wakePublish()
		}
		err := m.client.ServeResources(ctx, func(rctx context.Context, server, uri string) ([]byte, error) {
			srv, ok := m.compute.GetMCP(server)
			if !ok || srv.RootOnly {
				return nil, os.ErrPermission
			}
			wantBinding := srv.Binding
			if m.authFn != nil {
				auth, problem := m.authFn(rctx, contract.MCPAuthorizeRequest{
					Workspace:  m.workspace,
					SharedOnly: true,
					Action:     "read",
					Server:     server,
					URI:        uri,
					Binding:    srv.Binding,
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

// probeComputeCoreReady positively verifies that this running compute box has all core-tools
// prerequisites before the engine can negotiate core-tools-only mode for its sessions:
// usable dyna CLI, stock gh binary, live per-box mcpfs bridge Unix socket, mounted read-only
// /box/mcp FUSE tree serving a real executable /box/mcp/search script, and callsocket.
func probeComputeCoreReady(runDir string, hasCallSocket bool) bool {
	if !hasCallSocket {
		return false
	}
	if _, err := exec.LookPath("dyna"); err != nil {
		if _, statErr := os.Stat("/opt/dyna/bin/current/dyna"); statErr != nil {
			return false
		}
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return false
	}
	sockInfo, err := os.Stat(filepath.Join(runDir, "mcpfs", mcpfs.SocketName))
	if err != nil || sockInfo.Mode()&os.ModeSocket == 0 {
		return false
	}
	searchInfo, err := os.Stat("/box/mcp/search")
	if err != nil || !searchInfo.Mode().IsRegular() || searchInfo.Mode()&0o111 == 0 {
		return false
	}
	header := make([]byte, 12)
	f, err := os.Open("/box/mcp/search")
	if err != nil {
		return false
	}
	n, _ := f.Read(header)
	_ = f.Close()
	if !bytes.HasPrefix(header[:n], []byte("#!/bin/bash\n")) {
		return false
	}
	// Verify the FUSE child tree is genuinely read-only (not an ordinary writable directory).
	resolved := compute.ResolvePathBestEffort("/box/mcp")
	if probe, err := os.OpenFile(filepath.Join(resolved, ".dyna-ro-probe"), os.O_WRONLY|os.O_CREAT|os.O_EXCL, 0o600); err == nil {
		_ = probe.Close()
		_ = os.Remove(filepath.Join(resolved, ".dyna-ro-probe"))
		return false
	}
	return true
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
