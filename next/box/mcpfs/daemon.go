package mcpfs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

const (
	// SocketName is the per-box Unix socket inside <SocketsDir>/<scope>/ that the box mounts at /run/dyna/mcpfs.
	SocketName = "mcpfs.sock"
	// Mount and teardown can take longer than a health probe.
	controlTimeout = 10 * time.Second
	// maxCatalogBytes bounds a box's catalog JSON upload so one box cannot exhaust host daemon memory.
	maxCatalogBytes = 8 << 20
	// resourceErrorHeader carries a refused/failed resource read diagnostic from box-agent to the daemon.
	resourceErrorHeader = "X-Dyna-MCP-Error"
)

// DaemonConfig configures the host-side dyna-mcpfs daemon.
type DaemonConfig struct {
	ControlSocket string
	SocketsDir    string
	Driver        []string
	Timeout       time.Duration
	// SkipMount skips the kernel FUSE mount for unit tests where /dev/fuse is absent.
	SkipMount bool
}

// Daemon serves a host-only control socket for box register/unregister and one isolated
// folder per registered box scope containing its Unix socket and single-scope FUSE submount.
// It never dials room MCP URLs or runs room MCP commands itself; every catalog and lazy
// resource read comes from that box's own agent over its isolated per-box socket.
type Daemon struct {
	cfg DaemonConfig
	fs  *FS

	// lifecycleMu serializes RegisterScope, UnregisterScope, and closeAllBoxes without
	// ever blocking live readResource lookups (which only take the short mu lock).
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	boxes       map[string]*boxBridge
}

// ResourceRequest is pushed over a box's NDJSON stream when a FUSE reader opens a resource or cancels it.
type ResourceRequest struct {
	ID      string `json:"id"`
	Server  string `json:"server,omitempty"`
	Binding string `json:"binding,omitempty"`
	URI     string `json:"uri,omitempty"`
	Cancel  bool   `json:"cancel,omitempty"`
}

// NewDaemon constructs a host-side mcpfs daemon.
func NewDaemon(cfg DaemonConfig) *Daemon {
	d := &Daemon{
		cfg:   cfg,
		boxes: map[string]*boxBridge{},
	}
	d.fs = New(Options{
		Driver:       cfg.Driver,
		Timeout:      cfg.Timeout,
		ReadResource: d.readResource,
	})
	return d
}

// FS returns the underlying read-only mcpfs filesystem (used by tests and callers).
func (d *Daemon) FS() *FS { return d.fs }

// Serve runs the control socket, per-box bridges, and FUSE mount until ctx ends or the mount unmounts.
func (d *Daemon) Serve(ctx context.Context) error {
	if d.cfg.ControlSocket == "" || d.cfg.SocketsDir == "" {
		return errors.New("mcpfs daemon requires control socket and sockets directory")
	}
	if err := os.MkdirAll(filepath.Dir(d.cfg.ControlSocket), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(d.cfg.SocketsDir, 0o700); err != nil {
		return err
	}
	if err := os.Remove(d.cfg.ControlSocket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctrlListener, err := net.Listen("unix", d.cfg.ControlSocket)
	if err != nil {
		return err
	}
	if err := os.Chmod(d.cfg.ControlSocket, 0o600); err != nil {
		_ = ctrlListener.Close()
		return err
	}
	ctrlServer := &http.Server{Handler: d.controlHandler()}
	ctrlErr := make(chan error, 1)
	go func() { ctrlErr <- ctrlServer.Serve(ctrlListener) }()
	defer func() {
		_ = ctrlServer.Close()
		_ = os.Remove(d.cfg.ControlSocket)
		d.closeAllBoxes()
	}()

	_, _ = daemon.SdNotify(false, daemon.SdNotifyReady)

	select {
	case <-ctx.Done():
		return nil
	case err := <-ctrlErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// ScopeServerTools reports the server directories currently published in scope's FUSE tree
// and whether each server has at least one tool entry. Used for live tree verification in tests.
func (d *Daemon) ScopeServerTools(scope string) (bool, map[string]bool) {
	d.fs.mu.RLock()
	defer d.fs.mu.RUnlock()
	sc, ok := d.fs.scopes[scope]
	if !ok || sc == nil || sc.snapshot == nil || sc.snapshot.root == nil {
		return false, nil
	}
	out := make(map[string]bool)
	for name, child := range sc.snapshot.root.children {
		switch name {
		case "search", "tools", "resources", "skills":
			continue
		}
		hasTools := false
		if toolsDir := child.children["tools"]; toolsDir != nil && len(toolsDir.children) > 0 {
			hasTools = true
		}
		out[name] = hasTools
	}
	return true, out
}

func (d *Daemon) closeAllBoxes() {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	d.mu.Lock()
	bridges := make([]*boxBridge, 0, len(d.boxes))
	for id, b := range d.boxes {
		bridges = append(bridges, b)
		delete(d.boxes, id)
	}
	d.mu.Unlock()
	for _, b := range bridges {
		d.fs.Remove(b.scope)
		b.close()
	}
}

// RegisterScope ensures scope is registered with an isolated Unix socket and single-scope
// FUSE submount at <SocketsDir>/<scope>/tree. An already-registered healthy scope is reused
// untouched (never unmounted). Stale mount cleanup runs ONLY for a missing scope before MkdirAll.
func (d *Daemon) RegisterScope(scope string) (string, error) {
	if scope == "" || component(scope) != scope {
		return "", fmt.Errorf("invalid scope ID %q", scope)
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()

	d.mu.Lock()
	existing := d.boxes[scope]
	d.mu.Unlock()
	if existing != nil {
		if existing.healthy(d.cfg.SkipMount) {
			return existing.socketPath, nil
		}
		// Previously registered mount died (e.g. external unmount); tear down cleanly before remounting.
		d.mu.Lock()
		delete(d.boxes, scope)
		d.mu.Unlock()
		d.fs.Remove(scope)
		existing.close()
	}

	dir := filepath.Join(d.cfg.SocketsDir, scope)
	treeDir := filepath.Join(dir, "tree")
	if !d.cfg.SkipMount {
		// Clean up any stale/disconnected FUSE mountpoint left by an earlier crashed daemon
		// BEFORE os.MkdirAll(treeDir) (since MkdirAll itself fails with ENOTCONN on a dead mount).
		if _, lerr := os.Lstat(treeDir); lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
			_ = exec.Command("fusermount3", "-uz", "--", treeDir).Run()
		}
	}
	if err := d.fs.Replace(scope, nil); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		d.fs.Remove(scope)
		return "", err
	}
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		d.fs.Remove(scope)
		return "", err
	}
	sockPath := filepath.Join(dir, SocketName)
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.fs.Remove(scope)
		return "", err
	}
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		d.fs.Remove(scope)
		return "", err
	}
	// Box containers run with --userns=keep-id:uid=1000,gid=1000 (mapped to host user),
	// so 0600 inside the per-box directory lets that box dial it and blocks other host users.
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		d.fs.Remove(scope)
		return "", err
	}
	var mounted *fuse.Server
	if !d.cfg.SkipMount {
		mounted, err = d.fs.Mount(treeDir, scope)
		if err != nil {
			_ = exec.Command("fusermount3", "-uz", "--", treeDir).Run()
			mounted, err = d.fs.Mount(treeDir, scope)
		}
		if err != nil {
			_ = listener.Close()
			_ = os.Remove(sockPath)
			d.fs.Remove(scope)
			return "", fmt.Errorf("mount scope %s at %s: %w", scope, treeDir, err)
		}
	}
	bridge := newBoxBridge(d.fs, scope, sockPath, treeDir, listener, mounted)
	if mounted != nil {
		var tree unix.Stat_t
		err := unix.Lstat(treeDir, &tree)
		if err == nil {
			// Open it now: the number can name another mount once this one is gone, but the open file cannot.
			connection := strconv.FormatUint(uint64(unix.Minor(tree.Dev)), 10)
			bridge.abort, err = os.OpenFile(filepath.Join("/sys/fs/fuse/connections", connection, "abort"), os.O_WRONLY, 0)
		}
		if err != nil {
			log.Printf("mcpfs register %s: closing it can hang on a host whose / is private: %v", scope, err)
		}
	}
	d.mu.Lock()
	d.boxes[scope] = bridge
	d.mu.Unlock()
	bridge.start()
	return sockPath, nil
}

// UnregisterScope retires a box's scope binding, releases lookup mutex before unmounting so
// in-flight FUSE callbacks drain cleanly without deadlocking, and owns directory cleanup.
func (d *Daemon) UnregisterScope(scope string) error {
	if scope == "" || component(scope) != scope {
		return nil
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()

	d.mu.Lock()
	bridge := d.boxes[scope]
	delete(d.boxes, scope)
	d.mu.Unlock()

	d.fs.Remove(scope)
	if bridge != nil {
		bridge.close()
	}
	if d.cfg.SocketsDir != "" {
		if !d.cfg.SkipMount {
			treeDir := filepath.Join(d.cfg.SocketsDir, scope, "tree")
			if _, lerr := os.Lstat(treeDir); lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
				_ = exec.Command("fusermount3", "-uz", "--", treeDir).Run()
			}
		}
		if err := os.RemoveAll(filepath.Join(d.cfg.SocketsDir, scope)); err != nil {
			log.Printf("mcpfs unregister %s: remove scope dir: %v", scope, err)
			return err
		}
	}
	return nil
}

func (d *Daemon) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Scope string `json:"scope"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sockPath, err := d.RegisterScope(req.Scope)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Socket string `json:"socket"`
		}{Socket: sockPath})
	})
	mux.HandleFunc("POST /v1/unregister", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Scope string `json:"scope"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := d.UnregisterScope(req.Scope); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func (d *Daemon) readResource(ctx context.Context, scope, server, binding, uri string) (io.ReadCloser, error) {
	d.mu.Lock()
	bridge := d.boxes[scope]
	d.mu.Unlock()
	if bridge == nil {
		return nil, os.ErrNotExist
	}
	return bridge.readResource(ctx, server, binding, uri)
}

type boxBridge struct {
	fs         *FS
	scope      string
	socketPath string
	treeDir    string
	listener   net.Listener
	mounted    *fuse.Server
	abort      *os.File // ends the mount's FUSE connection; nil if the host has no control files
	server     *http.Server

	mu      sync.Mutex
	closed  bool
	sub     chan ResourceRequest
	pending map[string]*pendingResource
}

type pendingResource struct {
	ready chan error
	pr    *io.PipeReader
	pw    *io.PipeWriter
}

func newBoxBridge(fsys *FS, scope, socketPath, treeDir string, listener net.Listener, mounted *fuse.Server) *boxBridge {
	b := &boxBridge{
		fs:         fsys,
		scope:      scope,
		socketPath: socketPath,
		treeDir:    treeDir,
		listener:   listener,
		mounted:    mounted,
		pending:    map[string]*pendingResource{},
	}
	b.server = &http.Server{Handler: b.handler()}
	return b
}

func (b *boxBridge) healthy(skipMount bool) bool {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return false
	}
	var socket, tree unix.Stat_t
	if unix.Lstat(b.socketPath, &socket) != nil || socket.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return false
	}
	if !skipMount {
		// An external unmount exposes the ordinary directory next to the socket.
		// Require a separate FUSE filesystem, even on a FUSE-backed host directory.
		var fs unix.Statfs_t
		if unix.Lstat(b.treeDir, &tree) != nil || tree.Mode&unix.S_IFMT != unix.S_IFDIR || tree.Dev == socket.Dev ||
			unix.Statfs(b.treeDir, &fs) != nil || fs.Type != unix.FUSE_SUPER_MAGIC {
			return false
		}
	}
	return true
}

func (b *boxBridge) start() {
	go func() { _ = b.server.Serve(b.listener) }()
}

func (b *boxBridge) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	if b.sub != nil {
		close(b.sub)
		b.sub = nil
	}
	pending := b.pending
	b.pending = map[string]*pendingResource{}
	b.mu.Unlock()
	for _, call := range pending {
		call.fail(errors.New("mcpfs scope closed"))
	}
	_ = b.server.Close()
	if b.mounted != nil {
		// Unmount waits for the kernel to end the connection, which never happens while
		// another mount namespace (Podman's, on a host whose / is private) keeps a copy.
		// The box is gone, so end the connection first.
		if b.abort != nil {
			if _, err := b.abort.Write([]byte("1")); err != nil {
				log.Printf("mcpfs close %s: abort connection: %v", b.scope, err)
			}
			_ = b.abort.Close()
		}
		if err := b.mounted.Unmount(); err != nil && b.treeDir != "" {
			_ = exec.Command("fusermount3", "-uz", "--", b.treeDir).Run()
		}
	}
	_ = os.Remove(b.socketPath)
}

func (p *pendingResource) fail(err error) {
	select {
	case p.ready <- err:
	default:
	}
	_ = p.pw.CloseWithError(err)
}

func (b *boxBridge) sendLocked(req ResourceRequest) bool {
	if b.sub == nil {
		return false
	}
	select {
	case b.sub <- req:
		return true
	default:
		return false
	}
}

func (b *boxBridge) readResource(ctx context.Context, server, binding, uri string) (io.ReadCloser, error) {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	pr, pw := io.Pipe()
	call := &pendingResource{ready: make(chan error, 1), pr: pr, pw: pw}

	b.mu.Lock()
	if b.closed || b.sub == nil {
		b.mu.Unlock()
		_ = pr.Close()
		return nil, errors.New("box mcpfs resource bridge is not connected")
	}
	b.pending[id] = call
	sent := b.sendLocked(ResourceRequest{ID: id, Server: server, Binding: binding, URI: uri})
	if !sent {
		delete(b.pending, id)
	}
	b.mu.Unlock()
	if !sent {
		_ = pr.Close()
		return nil, errors.New("box mcpfs resource bridge queue is full")
	}

	cancelOnce := sync.OnceFunc(func() {
		call.fail(context.Canceled)
		b.mu.Lock()
		delete(b.pending, id)
		b.sendLocked(ResourceRequest{ID: id, Cancel: true})
		b.mu.Unlock()
	})
	stopCancel := context.AfterFunc(ctx, cancelOnce)

	select {
	case err := <-call.ready:
		if err != nil {
			stopCancel()
			cancelOnce()
			_ = pr.Close()
			return nil, err
		}
		return &cancelReadCloser{
			ReadCloser: pr,
			onClose: func() {
				stopCancel()
				cancelOnce()
			},
		}, nil
	case <-ctx.Done():
		stopCancel()
		cancelOnce()
		_ = pr.Close()
		return nil, ctx.Err()
	}
}

type cancelReadCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.onClose)
	return err
}

func (b *boxBridge) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/catalog", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxCatalogBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body) > maxCatalogBytes {
			http.Error(w, "catalog exceeds 8 MiB limit", http.StatusRequestEntityTooLarge)
			return
		}
		var servers []Server
		if err := json.Unmarshal(body, &servers); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		warn := ""
		if err := b.fs.Replace(b.scope, servers); err != nil {
			warn = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Warning string `json:"warning,omitempty"`
		}{Warning: warn})
	})
	mux.HandleFunc("GET /v1/resource-requests", func(w http.ResponseWriter, r *http.Request) {
		ch := make(chan ResourceRequest, 64)
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			http.Error(w, "closed", http.StatusGone)
			return
		}
		if b.sub != nil {
			close(b.sub)
		}
		b.sub = ch
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			if b.sub == ch {
				b.sub = nil
			}
			b.mu.Unlock()
		}()

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		flusher := http.NewResponseController(w)
		_ = flusher.Flush()
		enc := json.NewEncoder(w)
		for {
			select {
			case <-r.Context().Done():
				return
			case req, ok := <-ch:
				if !ok {
					return
				}
				if err := enc.Encode(req); err != nil {
					return
				}
				if err := flusher.Flush(); err != nil {
					return
				}
			}
		}
	})
	mux.HandleFunc("POST /v1/resource-answer", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		b.mu.Lock()
		call := b.pending[id]
		delete(b.pending, id)
		b.mu.Unlock()
		if call == nil {
			w.WriteHeader(http.StatusGone)
			return
		}
		if msg := r.Header.Get(resourceErrorHeader); msg != "" {
			call.fail(errors.New(msg))
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case call.ready <- nil:
		default:
			w.WriteHeader(http.StatusGone)
			return
		}
		_, err := io.Copy(call.pw, io.LimitReader(r.Body, maxResource+1))
		_ = call.pw.CloseWithError(err)
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func unixHTTPClient(socketPath string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			ResponseHeaderTimeout: controlTimeout,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: controlTimeout}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
}

// Health verifies that a host mcpfs daemon is actively serving GET /v1/health on controlSocket.
func Health(ctx context.Context, controlSocket string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://mcpfs/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := unixHTTPClient(controlSocket, time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mcpfs health: status %d", resp.StatusCode)
	}
	return nil
}

// Register registers scope with a running host mcpfs daemon over its host-only control socket.
func Register(ctx context.Context, controlSocket, scope string) (string, error) {
	payload, _ := json.Marshal(struct {
		Scope string `json:"scope"`
	}{Scope: scope})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mcpfs/v1/register", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := unixHTTPClient(controlSocket, controlTimeout).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", fmt.Errorf("mcpfs register %s: %s", scope, string(bytes.TrimSpace(msg)))
	}
	var out struct {
		Socket string `json:"socket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Socket, nil
}

// Unregister retires scope from a running host mcpfs daemon.
func Unregister(ctx context.Context, controlSocket, scope string) error {
	payload, _ := json.Marshal(struct {
		Scope string `json:"scope"`
	}{Scope: scope})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mcpfs/v1/unregister", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := unixHTTPClient(controlSocket, controlTimeout).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("mcpfs unregister %s: %s", scope, string(bytes.TrimSpace(msg)))
	}
	return nil
}

// BoxClient is used by box-agent inside a container to push catalog snapshots and answer lazy
// resource reads over its isolated /run/dyna/mcpfs/mcpfs.sock socket.
type BoxClient struct {
	socketPath string
	http       *http.Client
}

// NewBoxClient creates a client talking to the box's isolated mcpfs bridge socket.
func NewBoxClient(socketPath string) *BoxClient {
	// Bound connection setup, but let the resource stream live until its context ends.
	return &BoxClient{socketPath: socketPath, http: unixHTTPClient(socketPath, 0)}
}

// ReplaceCatalog pushes the box's complete authorized server catalog to the host mcpfs daemon.
func (c *BoxClient) ReplaceCatalog(ctx context.Context, servers []Server) error {
	if servers == nil {
		servers = []Server{}
	}
	data, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mcpfs/v1/catalog", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("mcpfs catalog push: %s", string(bytes.TrimSpace(msg)))
	}
	return nil
}

// ServeResources subscribes to lazy resource read requests from the host daemon and dispatches each
// concurrently to readFn with per-request cancellation. Returns when the stream closes or ctx ends.
func (c *BoxClient) ServeResources(ctx context.Context, readFn func(ctx context.Context, server, uri string) ([]byte, error)) error {
	return c.ServeResourcesWithBinding(ctx, nil, func(ctx context.Context, server, _ string, uri string) ([]byte, error) {
		return readFn(ctx, server, uri)
	})
}

// ServeResourcesWithBinding subscribes to lazy resource read requests carrying each entry's catalog
// binding incarnation and invokes onConnect once the HTTP 200 stream is established.
func (c *BoxClient) ServeResourcesWithBinding(ctx context.Context, onConnect func(), readFn func(ctx context.Context, server, binding, uri string) ([]byte, error)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://mcpfs/v1/resource-requests", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mcpfs resource stream: status %d", resp.StatusCode)
	}
	if onConnect != nil {
		onConnect()
	}

	var mu sync.Mutex
	cancels := map[string]context.CancelFunc{}
	defer func() {
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
	}()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var rreq ResourceRequest
		if err := json.Unmarshal(scanner.Bytes(), &rreq); err != nil {
			return err
		}
		if rreq.Cancel {
			mu.Lock()
			if cancel := cancels[rreq.ID]; cancel != nil {
				cancel()
				delete(cancels, rreq.ID)
			}
			mu.Unlock()
			continue
		}
		reqCtx, cancel := context.WithCancel(ctx)
		mu.Lock()
		cancels[rreq.ID] = cancel
		mu.Unlock()
		go func(rreq ResourceRequest, reqCtx context.Context, cancel context.CancelFunc) {
			defer func() {
				cancel()
				mu.Lock()
				delete(cancels, rreq.ID)
				mu.Unlock()
			}()
			data, readErr := readFn(reqCtx, rreq.Server, rreq.Binding, rreq.URI)
			// Not reqCtx: closing a finished read cancels it, which can close the pooled connection the next answer already
			// uses, and that answer's reader would wait forever.
			c.sendResourceAnswer(ctx, rreq.ID, data, readErr)
		}(rreq, reqCtx, cancel)
	}
	return scanner.Err()
}

func sanitizeHeaderError(msg string) string {
	clean := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, msg))
	if len(clean) > 1024 {
		clean = strings.ToValidUTF8(clean[:1024], "")
	}
	if clean == "" {
		return "resource read failed"
	}
	return clean
}

func (c *BoxClient) sendResourceAnswer(ctx context.Context, id string, data []byte, readErr error) {
	u := "http://mcpfs/v1/resource-answer?id=" + url.QueryEscape(id)
	var body io.Reader = bytes.NewReader(data)
	if readErr != nil {
		body = nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return
	}
	if readErr != nil {
		req.Header.Set(resourceErrorHeader, sanitizeHeaderError(readErr.Error()))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}
