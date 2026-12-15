package mcpfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sync/semaphore"
)

// ResourceReader must honor ctx during both the request and body reads. It
// must authorize the URI in the supplied scope, including after a refresh.
type ResourceReader func(ctx context.Context, scope, server, uri string) (io.ReadCloser, error)

// ResourceBindingReader is like ResourceReader and also receives the catalog's opaque Binding
// incarnation so callers reject reads against a replaced server even if the catalog lagged.
type ResourceBindingReader func(ctx context.Context, scope, server, binding, uri string) (io.ReadCloser, error)

type Options struct {
	Driver                  []string // command prefix in the box, default ["dyna", "mcp"]
	ReadResource            ResourceReader
	ReadResourceWithBinding ResourceBindingReader
	Timeout                 time.Duration // default 30 seconds
}

type FS struct {
	driver    string
	read      ResourceReader
	readBound ResourceBindingReader
	timeout   time.Duration
	publish   sync.Mutex // serialize catalog edits, never taken by filesystem readers
	memory    *semaphore.Weighted
	mu        sync.RWMutex
	scopes    map[string]*scope
}

type scope struct {
	id  string
	ino uint64 // stable across replacements for bind mounts
	*snapshot
}

func New(opts Options) *FS {
	if len(opts.Driver) == 0 {
		opts.Driver = []string{"dyna", "mcp"}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	return &FS{driver: command(opts.Driver), read: opts.ReadResource, readBound: opts.ReadResourceWithBinding, timeout: opts.Timeout, scopes: make(map[string]*scope), memory: semaphore.NewWeighted(256 << 20)}
}

// Replace atomically publishes a complete scope snapshot. A malformed server
// is omitted and reported without suppressing healthy peers. Discovery and
// network I/O never run under the filesystem lock.
func (f *FS) Replace(id string, servers []Server) error {
	if id == "" || component(id) != id {
		return fmt.Errorf("invalid scope ID %q", id)
	}
	f.publish.Lock()
	defer f.publish.Unlock()
	s := f.scopes[id]
	if s == nil {
		s = &scope{id: id}
	}
	next, err := catalog(f.driver, servers, s.snapshot)
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.snapshot == nil {
		s.ino = next.root.ino
		f.scopes[id] = s
	}
	s.snapshot = next
	return err
}

// Remove retires the binding, so reusing an ID cannot reauthorize old mounts.
func (f *FS) Remove(id string) {
	f.publish.Lock()
	defer f.publish.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.scopes[id]; s != nil {
		s.snapshot = nil
		delete(f.scopes, id)
	}
}

// Mount serves all scopes as separate subdirectories, or one existing scope
// directly at dir if id is nonempty. Only bind the caller's subdirectory into
// its box. Non-nil fs.Options leave entry, attribute and negative TTLs zero.
func (f *FS) Mount(dir, id string) (*fuse.Server, error) {
	root, err := f.root(id)
	if err != nil {
		return nil, err
	}
	return fs.Mount(dir, root, &fs.Options{MountOptions: fuse.MountOptions{Name: "mcpfs", FsName: "dyna-mcpfs", Options: []string{"ro"}}})
}

func (f *FS) root(id string) (*node, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if id != "" && f.scopes[id] == nil {
		return nil, errors.New("unknown MCP scope")
	}
	return &node{fsys: f, scope: f.scopes[id]}, nil
}

// A bind mount pins a scope. Resolve every other inode in the current
// snapshot, so closed files and old directories cannot pin an entire tree.
type node struct {
	fs.Inode
	fsys  *FS
	scope *scope // nil at the host mount root
	ino   uint64 // zero at a scope root
}

// Caller holds fsys.mu. A stale node may not open or enumerate new data.
func (n *node) current() *entry {
	if n.scope.snapshot == nil {
		return nil
	}
	if n.ino == 0 {
		return n.scope.root
	}
	return n.scope.byIno[n.ino]
}

type observation struct {
	generation uint64
	size       uint64
	digest     [sha256.Size]byte
	changed    time.Time
}

func (e *entry) attr() fuse.Attr {
	switch {
	case e == nil || e.children != nil:
		return fuse.Attr{Mode: syscall.S_IFDIR | 0555, Nlink: 2}
	case e.resource != nil:
		a := fuse.Attr{Mode: syscall.S_IFREG | 0444, Size: e.resource.Size, Nlink: e.links}
		if o := e.observed; o != nil {
			a.Size = o.size
			a.SetTimes(nil, &o.changed, nil)
		}
		return a
	default:
		return fuse.Attr{Mode: syscall.S_IFREG | 0555, Size: uint64(len(e.script)), Nlink: e.links}
	}
}

func (n *node) Getattr(_ context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if open, ok := fh.(*handle); ok {
		out.Attr = open.attr
		return 0
	}
	n.fsys.mu.RLock()
	defer n.fsys.mu.RUnlock()
	var file *entry
	if n.scope != nil {
		file = n.current()
		if file == nil {
			return syscall.ESTALE
		}
	}
	out.Attr = file.attr()
	return 0
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	f := n.fsys
	f.mu.RLock()
	defer f.mu.RUnlock()
	child := &node{fsys: f, scope: n.scope}
	var ino, generation uint64
	if n.scope == nil {
		child.scope = f.scopes[name]
		if child.scope == nil {
			return nil, syscall.ENOENT
		}
		ino = child.scope.ino
		out.Attr = child.scope.root.attr()
	} else {
		dir := n.current()
		if dir == nil {
			return nil, syscall.ESTALE
		}
		file := dir.children[name]
		if file == nil {
			return nil, syscall.ENOENT
		}
		ino = file.ino
		child.ino = ino
		// For a path stat with no handle, go-fuse may substitute any open
		// handle on that node. Give changed snapshots a fresh kernel node
		// while keeping the advertised inode number stable across aliases.
		if file.observed != nil {
			generation = file.observed.generation
		}
		out.Attr = file.attr()
	}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: out.Mode & syscall.S_IFMT, Ino: ino, Gen: generation}), 0
}

func (n *node) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	f := n.fsys
	f.mu.RLock()
	defer f.mu.RUnlock()
	var list []fuse.DirEntry
	if n.scope == nil {
		for _, id := range slices.Sorted(maps.Keys(f.scopes)) {
			list = append(list, fuse.DirEntry{Name: id, Mode: syscall.S_IFDIR, Ino: f.scopes[id].ino})
		}
	} else {
		dir := n.current()
		if dir == nil {
			return nil, syscall.ESTALE
		}
		for _, name := range slices.Sorted(maps.Keys(dir.children)) {
			child := dir.children[name]
			list = append(list, fuse.DirEntry{Name: name, Mode: child.attr().Mode, Ino: child.ino})
		}
	}
	return fs.NewListDirStream(list), 0
}

const (
	maxResource = 16 << 20
	// io.ReadAll holds both the growing chunks and the final copy. Reserve
	// for those plus growth slack before even asking the upstream for a body.
	readReservation = 3 * maxResource
)

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_ACCMODE|syscall.O_TRUNC|syscall.O_CREAT|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if n.scope == nil {
		return nil, 0, syscall.EISDIR
	}
	f := n.fsys
	f.mu.RLock()
	file := n.current()
	f.mu.RUnlock()
	if file == nil {
		return nil, 0, syscall.ESTALE
	}
	if file.children != nil {
		return nil, 0, syscall.EISDIR
	}
	r := file.resource
	if r == nil {
		return &handle{data: file.script, attr: file.attr()}, fuse.FOPEN_KEEP_CACHE, 0
	}
	if f.readBound == nil && f.read == nil {
		return nil, 0, syscall.EIO
	}
	if r.Size > maxResource {
		return nil, 0, syscall.EFBIG
	}
	if !f.memory.TryAcquire(readReservation) {
		return nil, 0, syscall.EBUSY
	}
	var retained int64
	defer func() { f.memory.Release(readReservation - retained) }()
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	var (
		body io.ReadCloser
		err  error
	)
	if f.readBound != nil {
		body, err = f.readBound(ctx, n.scope.id, file.server, file.binding, r.URI)
	} else {
		body, err = f.read(ctx, n.scope.id, file.server, r.URI)
	}
	if err != nil {
		return nil, 0, syscall.EIO
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxResource+1))
	if err != nil || ctx.Err() != nil {
		return nil, 0, syscall.EIO
	}
	if len(data) > maxResource {
		return nil, 0, syscall.EFBIG
	}
	digest := sha256.Sum256(data)
	f.mu.Lock()
	defer f.mu.Unlock()
	if n.current() != file {
		return nil, 0, syscall.ESTALE
	}
	if old := file.observed; old == nil || old.digest != digest {
		changed := time.Now().Round(0)
		gen := uint64(1)
		if old != nil {
			gen = old.generation + 1
			if !changed.After(old.changed) {
				changed = old.changed.Add(time.Nanosecond)
			}
		}
		file.observed = &observation{generation: gen, size: uint64(len(data)), digest: digest, changed: changed}
	}
	retained = int64(cap(data))
	return &handle{data: data, attr: file.attr(), memory: f.memory}, fuse.FOPEN_DIRECT_IO, 0
}

type handle struct {
	data   []byte
	attr   fuse.Attr
	memory *semaphore.Weighted // nil for catalog-backed scripts
}

// go-fuse recycles its handle slots. Drop the slice immediately rather than
// retaining every closed snapshot until that slot is allocated again.
func (h *handle) Release(context.Context) syscall.Errno {
	n := cap(h.data)
	h.data = nil
	if h.memory != nil {
		h.memory.Release(int64(n))
	}
	return 0
}

func (h *handle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	data := h.data
	if off < 0 {
		return nil, syscall.EINVAL
	}
	if off >= int64(len(data)) {
		return fuse.ReadResultData(nil), 0
	}
	return fuse.ReadResultData(data[off:min(int(off)+len(dest), len(data))]), 0
}
