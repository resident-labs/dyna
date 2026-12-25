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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcpcatalog"
	"github.com/resident-labs/dyna/contract"
)

const (
	// mcpDiscoverTimeout bounds a single room MCP server's catalog discovery so one
	// unresponsive server never blocks healthy peers or box startup.
	mcpDiscoverTimeout = 30 * time.Second
	// Keep one oversized server from crowding out the rest of a CLI response.
	maxSingleServerCatalogBytes = 4 << 20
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
	binding  string
	rootOnly bool
	cancel   context.CancelFunc
}

// mcpCatalog tracks live room servers and the tools and resources they advertise.
type mcpCatalog struct {
	boxCtx  context.Context
	compute *compute.Server
	bundles []string

	notice func(string)

	// refreshMu serializes Refresh/Apply so concurrent refreshes never update compute.Server
	// and catalog state out of order.
	refreshMu sync.Mutex

	mu       sync.Mutex
	bindings map[string]*boundMCPServer
	catalogs map[string]mcpcatalog.Server
	stopped  bool
}

func newMCPCatalog(boxCtx context.Context, srv *compute.Server, bundles []string) *mcpCatalog {
	return &mcpCatalog{
		boxCtx:   boxCtx,
		compute:  srv,
		bundles:  slices.Clone(bundles),
		bindings: map[string]*boundMCPServer{},
		catalogs: map[string]mcpcatalog.Server{},
	}
}

// Refresh reloads the authorized room MCP server definitions from mounted add-on bundles,
// updates compute.Server live, retries any failed discovery, and replaces stale bindings.
func (m *mcpCatalog) Refresh() error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	servers, err := readMCPAddons(m.bundles)
	m.applyLocked(servers)
	return err
}

// Apply transitions the box to the exact authorized server map. Unchanged servers with
// successful discovery retain their engine-owned Binding and cached catalog; servers whose
// discovery previously failed are retried; removed or re-bound servers cancel in-flight
// discovery and update cleanly.
func (m *mcpCatalog) Apply(servers map[string]compute.MCPServer) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.applyLocked(servers)
}

func (m *mcpCatalog) applyLocked(servers map[string]compute.MCPServer) {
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
		return
	}
	for name, cfg := range normalized {
		prev := m.bindings[name]
		if prev != nil && prev.binding == cfg.Binding && prev.rootOnly == cfg.RootOnly {
			// Discovery already retries until the binding changes.
			continue
		} else if prev != nil && prev.cancel != nil {
			cancels = append(cancels, prev.cancel)
		}
		dctx, cancel := context.WithCancel(m.boxCtx)
		m.bindings[name] = &boundMCPServer{
			binding:  cfg.Binding,
			rootOnly: cfg.RootOnly,
			cancel:   cancel,
		}
		m.catalogs[name] = mcpcatalog.Server{Binding: cfg.Binding, Name: name}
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
	}
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, d := range start {
		go m.discoverOne(d.ctx, d.name, d.binding)
	}
}

func (m *mcpCatalog) discoverOne(ctx context.Context, name, binding string) {
	backoff := time.Second
	const maxDiscoverBackoff = 30 * time.Second
	for {
		dctx, cancel := context.WithTimeout(ctx, mcpDiscoverTimeout)
		discovered, err := m.compute.DiscoverServer(dctx, m.boxCtx, name, binding)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("MCP discover %s (retrying in %s): %v", name, backoff, err)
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
		if raw, merr := json.Marshal(discovered); merr == nil && len(raw) > maxSingleServerCatalogBytes {
			m.catalogs[name] = mcpcatalog.Server{Binding: binding, Name: name}
			m.mu.Unlock()
			msg := fmt.Sprintf("MCP server %s catalog (%d bytes) exceeds per-server limit and was omitted from MCP search", name, len(raw))
			log.Print(msg)
			if m.notice != nil {
				m.notice(msg)
			}

			return
		}

		m.catalogs[name] = discovered
		m.mu.Unlock()
		return
	}
}

// The room section is shared with workflow agents, so omit root-only servers.
func (m *mcpCatalog) roomToolNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for name, server := range m.catalogs {
		if m.bindings[name].rootOnly {
			continue
		}
		for _, tool := range server.Tools {
			names = append(names, name+"/"+tool.Name)
		}
	}
	slices.Sort(names)
	return names
}

// AuthorizedCatalog includes only the current bindings granted to the caller.
func (m *mcpCatalog) AuthorizedCatalog(allowed map[string]string) []mcpcatalog.Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]mcpcatalog.Server, 0, len(allowed))
	for name, wantBinding := range allowed {
		b := m.bindings[name]

		if b == nil || (wantBinding != "" && b.binding != wantBinding) {
			continue
		}
		if cat, ok := m.catalogs[name]; ok {
			out = append(out, cat)
		}
	}
	slices.SortFunc(out, func(a, b mcpcatalog.Server) int { return cmp.Compare(a.Name, b.Name) })
	return out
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

// wireBoxMCPHandlers binds Client's box-local /v1/mcp.{invoke,read,catalog} endpoints
// to live engine authorization (client.MCPAuthorize) and box-local computeCalls / mcpCat.
func wireBoxMCPHandlers(client *Client, boxCtx context.Context, workspace string, computeCalls *compute.Server, mcpCat *mcpCatalog) {
	client.workspace = workspace
	client.mcpInvoke = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPInvokeRequest) (contract.MCPInvokeResponse, *contract.Error) {
		// An explicit binding pins the call to one server incarnation.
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
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPCatalogResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPCatalogResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP catalog access denied"}
		}
		servers := mcpCat.AuthorizedCatalog(auth.AllowedServers)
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
