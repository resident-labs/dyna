package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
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
	// mcpReconnectDelay is the backoff when reconnecting to the host dyna-mcpfs daemon socket.
	mcpReconnectDelay = time.Second
)

// readMCPAddons loads only the enabled MCP server entries from the box's mounted add-on bundles
// in precedence order (global then room; root-addons are mounted only in root boxes).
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
		servers[name] = compute.MCPServer{
			URL:      item.URL,
			Command:  item.Command,
			Args:     slices.Clone(item.Args),
			RootOnly: item.RootOnly,
		}
	}
	return servers, errors.Join(errs...)
}

func mcpServerDigest(cfg compute.MCPServer) [32]byte {
	data, _ := json.Marshal(struct {
		URL      string            `json:"url"`
		Headers  map[string]string `json:"headers"`
		Command  string            `json:"command"`
		Args     []string          `json:"args"`
		RootOnly bool              `json:"rootOnly"`
	}{cfg.URL, cfg.Headers, cfg.Command, cfg.Args, cfg.RootOnly})
	return sha256.Sum256(data)
}

type boundMCPServer struct {
	digest [32]byte
	id     string
	cancel context.CancelFunc
}

// mcpCatalog manages box-local room MCP server discovery, live refresh, opaque per-server
// binding identities, host dyna-mcpfs catalog pushing, and workflow-agent /box/mcp path scoping.
type mcpCatalog struct {
	boxCtx   context.Context
	compute  *compute.Server
	client   *mcpfs.BoxClient
	bundles  []string
	loadFn   func() (map[string]compute.MCPServer, error)
	discover time.Duration

	mu       sync.Mutex
	bindings map[string]*boundMCPServer
	catalogs map[string]mcpfs.Server
	rootOnly map[string]bool
	stopped  bool
}

func newMCPCatalog(boxCtx context.Context, srv *compute.Server, socketPath string, bundles []string) *mcpCatalog {
	var client *mcpfs.BoxClient
	if socketPath != "" {
		client = mcpfs.NewBoxClient(socketPath)
	}
	return &mcpCatalog{
		boxCtx:   boxCtx,
		compute:  srv,
		client:   client,
		bundles:  slices.Clone(bundles),
		discover: mcpDiscoverTimeout,
		bindings: map[string]*boundMCPServer{},
		catalogs: map[string]mcpfs.Server{},
		rootOnly: map[string]bool{},
	}
}

// Refresh reloads the authorized room MCP server definitions, updates compute.Server live,
// starts non-blocking background discovery only for added/changed servers, and pushes the
// updated catalog to the host dyna-mcpfs daemon.
func (m *mcpCatalog) Refresh(ctx context.Context) error {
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
	return m.Apply(ctx, servers)
}

// Apply transitions the box to the exact authorized server map. Unchanged servers retain
// their opaque Binding ID and discovered catalog; removed or reconfigured servers cancel
// in-flight discovery and receive a fresh Binding ID if later re-added.
func (m *mcpCatalog) Apply(ctx context.Context, servers map[string]compute.MCPServer) error {
	m.compute.SetMCP(servers)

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
	nextRootOnly := make(map[string]bool)
	for name, cfg := range servers {
		if cfg.RootOnly {
			nextRootOnly[name] = true
		}
		digest := mcpServerDigest(cfg)
		if prev := m.bindings[name]; prev != nil && prev.digest == digest {
			continue
		} else if prev != nil && prev.cancel != nil {
			cancels = append(cancels, prev.cancel)
		}
		bindingID := rand.Text()
		dctx, cancel := context.WithCancel(m.boxCtx)
		m.bindings[name] = &boundMCPServer{digest: digest, id: bindingID, cancel: cancel}
		// Advertise an empty placeholder immediately so /box/mcp/<name> exists while discovering.
		m.catalogs[name] = mcpfs.Server{Binding: bindingID, Name: name}
		start = append(start, toDiscover{name: name, binding: bindingID, ctx: dctx})
	}
	for name, prev := range m.bindings {
		if _, ok := servers[name]; ok {
			continue
		}
		if prev.cancel != nil {
			cancels = append(cancels, prev.cancel)
		}
		delete(m.bindings, name)
		delete(m.catalogs, name)
	}
	m.rootOnly = nextRootOnly
	snapshot := m.snapshotLocked()
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, d := range start {
		go m.discoverOne(d.ctx, d.name, d.binding)
	}
	return m.push(ctx, snapshot)
}

func (m *mcpCatalog) discoverOne(ctx context.Context, name, binding string) {
	dctx, cancel := context.WithTimeout(ctx, m.discover)
	defer cancel()
	discovered, err := m.compute.DiscoverServer(dctx, m.boxCtx, name, binding)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("mcpfs discover %s: %v", name, err)
		}
		return
	}
	m.mu.Lock()
	cur := m.bindings[name]
	if m.stopped || cur == nil || cur.id != binding {
		m.mu.Unlock()
		return
	}
	m.catalogs[name] = discovered
	snapshot := m.snapshotLocked()
	m.mu.Unlock()
	if err := m.push(m.boxCtx, snapshot); err != nil && m.boxCtx.Err() == nil {
		log.Printf("mcpfs push %s: %v", name, err)
	}
}

func (m *mcpCatalog) snapshotLocked() []mcpfs.Server {
	names := slices.Sorted(maps.Keys(m.catalogs))
	out := make([]mcpfs.Server, 0, len(names))
	for _, name := range names {
		out = append(out, m.catalogs[name])
	}
	return out
}

func (m *mcpCatalog) push(ctx context.Context, snapshot []mcpfs.Server) error {
	if m.client == nil {
		return nil
	}
	return m.client.ReplaceCatalog(ctx, snapshot)
}

// Run keeps the lazy resource bridge connected to /run/dyna/mcpfs/mcpfs.sock and re-pushes
// the latest catalog snapshot whenever the bridge connects or reconnects.
func (m *mcpCatalog) Run(ctx context.Context) {
	if m.client == nil {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		snapshot := m.snapshotLocked()
		m.mu.Unlock()
		_ = m.push(ctx, snapshot)
		err := m.client.ServeResources(ctx, func(rctx context.Context, server, uri string) ([]byte, error) {
			return m.compute.ReadResource(rctx, m.boxCtx, server, uri)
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
		case <-time.After(mcpReconnectDelay):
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
// usable dyna CLI, stock gh binary, mounted /box/mcp + per-box mcpfs bridge socket, and callsocket.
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
	if _, err := os.Stat(filepath.Join(runDir, "mcpfs", mcpfs.SocketName)); err != nil {
		return false
	}
	if info, err := os.Stat("/box/mcp"); err != nil || !info.IsDir() {
		return false
	}
	return true
}

// CheckAgentPath enforces workflow-agent file-read scoping under /box/mcp.
// Read-only agents are blocked earlier by compute.Executor; writable agents may read
// non-root-only server trees, and when a root box exposes any root-only servers, root-only
// server paths and the mixed merged views (., search, tools, resources, skills) are refused.
func (m *mcpCatalog) CheckAgentPath(_ contract.ToolScope, relPath string) error {
	m.mu.Lock()
	hasRootOnly := len(m.rootOnly) > 0
	if !hasRootOnly {
		m.mu.Unlock()
		return nil
	}
	rootOnly := maps.Clone(m.rootOnly)
	m.mu.Unlock()

	clean := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
	if clean == "" || clean == "." {
		return errors.New("workflow agents cannot list the root /box/mcp directory in a root box with root-only servers; read a specific non-root-only server directory directly")
	}
	first, _, _ := strings.Cut(clean, "/")
	switch first {
	case "search", "tools", "resources", "skills":
		return fmt.Errorf("workflow agents cannot read /box/mcp/%s in a root box with root-only servers; read a specific non-root-only server directory directly", first)
	}
	serverName := strings.TrimPrefix(first, "~server-")
	if rootOnly[serverName] {
		return fmt.Errorf("MCP server %s is root-only and unavailable to workflow agents", serverName)
	}
	return nil
}
