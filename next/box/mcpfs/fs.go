package mcpfs

import (
	"context"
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
)

// ResourceReader must honor ctx during both the request and body reads. It
// must authorize the URI in the supplied scope, including after a refresh.
type ResourceReader func(ctx context.Context, scope, server, uri string) (io.ReadCloser, error)

type Options struct {
	Driver       []string // command prefix in the box, default ["dyna", "mcp"]
	ReadResource ResourceReader
	Timeout      time.Duration // default 30 seconds
}

type FS struct {
	driver  string
	read    ResourceReader
	timeout time.Duration
	mu      sync.RWMutex
	scopes  map[string]*scope
}

type scope struct {
	id         string
	ino        uint64 // stable across replacements for bind mounts
	generation uint64
	root       *entry
}

func New(opts Options) *FS {
	if len(opts.Driver) == 0 {
		opts.Driver = []string{"dyna", "mcp"}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	return &FS{driver: command(opts.Driver), read: opts.ReadResource, timeout: opts.Timeout, scopes: make(map[string]*scope)}
}

// Replace atomically publishes a complete scope snapshot. A malformed server
// is omitted and reported without suppressing healthy peers. Discovery and
// network I/O never run under the filesystem lock.
func (f *FS) Replace(id string, servers []Server) error {
	if id == "" || component(id) != id {
		return fmt.Errorf("invalid scope ID %q", id)
	}
	root, err := catalog(f.driver, servers)
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scopes[id]
	if s == nil {
		s = &scope{id: id, ino: root.ino}
		f.scopes[id] = s
	}
	s.generation++
	s.root = root
	return err
}

// Remove retires the binding, so reusing an ID cannot reauthorize old mounts.
func (f *FS) Remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.scopes[id]; s != nil {
		s.root = nil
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

// A bind mount pins its scope root. Its children belong to one immutable
// generation, with fresh inode numbers on refresh, so the kernel cannot
// reuse old cached scripts. Open files keep their own snapshot across seeks.
type node struct {
	fs.Inode
	fsys       *FS
	scope      *scope // nil at the host mount root
	file       *entry // nil at a scope root
	generation uint64
}

// Caller holds fsys.mu. A stale node may not open or enumerate new data.
func (n *node) current() *entry {
	if n.scope.root == nil || n.file != nil && n.generation != n.scope.generation {
		return nil
	}
	if n.file == nil {
		return n.scope.root
	}
	return n.file
}

func (e *entry) attr() fuse.Attr {
	switch {
	case e == nil || e.children != nil:
		return fuse.Attr{Mode: syscall.S_IFDIR | 0555, Nlink: 2}
	case e.resource != nil:
		return fuse.Attr{Mode: syscall.S_IFREG | 0444, Size: e.resource.Size, Nlink: e.links}
	default:
		return fuse.Attr{Mode: syscall.S_IFREG | 0555, Size: uint64(len(e.script)), Nlink: e.links}
	}
}

func (n *node) Getattr(_ context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Attr = n.file.attr()
	if data, ok := fh.(contents); ok {
		out.Size = uint64(len(data))
	}
	return 0
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	f := n.fsys
	f.mu.RLock()
	defer f.mu.RUnlock()
	child := &node{fsys: f, scope: n.scope}
	var ino uint64
	if n.scope == nil {
		child.scope = f.scopes[name]
		if child.scope == nil {
			return nil, syscall.ENOENT
		}
		ino = child.scope.ino
	} else {
		dir := n.current()
		if dir == nil {
			return nil, syscall.ESTALE
		}
		child.file = dir.children[name]
		if child.file == nil {
			return nil, syscall.ENOENT
		}
		child.generation = n.scope.generation
		ino = child.file.ino
	}
	out.Attr = child.file.attr()
	return n.NewInode(ctx, child, fs.StableAttr{Mode: out.Mode & syscall.S_IFMT, Ino: ino}), 0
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

const maxResource = 16 << 20

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_ACCMODE|syscall.O_TRUNC|syscall.O_CREAT|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if n.file == nil || n.file.children != nil {
		return nil, 0, syscall.EISDIR
	}
	f := n.fsys
	f.mu.RLock()
	file := n.current()
	f.mu.RUnlock()
	if file == nil {
		return nil, 0, syscall.ESTALE
	}
	r := file.resource
	if r == nil {
		return contents(file.script), fuse.FOPEN_KEEP_CACHE, 0
	}
	if f.read == nil {
		return nil, 0, syscall.EIO
	}
	if r.Size > maxResource {
		return nil, 0, syscall.EFBIG
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	body, err := f.read(ctx, n.scope.id, file.server, r.URI)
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
	// A replacement while the server was answering may have revoked this URI.
	f.mu.RLock()
	current := n.current()
	f.mu.RUnlock()
	if current == nil {
		return nil, 0, syscall.ESTALE
	}
	return contents(data), fuse.FOPEN_DIRECT_IO, 0
}

type contents []byte

func (data contents) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if off < 0 {
		return nil, syscall.EINVAL
	}
	if off >= int64(len(data)) {
		return fuse.ReadResultData(nil), 0
	}
	return fuse.ReadResultData(data[off:min(int(off)+len(dest), len(data))]), 0
}
