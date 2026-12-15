package mcpfs

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// Exercise go-fuse nodes even in containers without /dev/fuse.
func testRoot(t *testing.T, f *FS, id string) *node {
	t.Helper()
	root, err := f.root(id)
	if err != nil {
		t.Fatal(err)
	}
	fs.NewNodeFS(root, &fs.Options{})
	return root
}

func lookup(t *testing.T, n *node, p string) *node {
	t.Helper()
	for part := range strings.SplitSeq(p, "/") {
		child, errno := n.Lookup(t.Context(), part, &fuse.EntryOut{})
		if errno != 0 {
			t.Fatalf("lookup %q in %q: %v", part, p, errno)
		}
		n = child.Operations().(*node)
	}
	return n
}

func listing(t *testing.T, n *node) string {
	t.Helper()
	stream, errno := n.Readdir(t.Context())
	if errno != 0 {
		t.Fatal(errno)
	}
	defer stream.Close()
	var names []string
	for stream.HasNext() {
		item, errno := stream.Next()
		if errno != 0 {
			t.Fatal(errno)
		}
		names = append(names, item.Name)
	}
	return strings.Join(names, " ")
}

func TestScopeLifetime(t *testing.T) {
	f := New(Options{})
	for _, id := range []string{"", ".", "..", "a/b", "\x00", "bad\nname"} {
		if err := f.Replace(id, nil); err == nil {
			t.Fatalf("accepted scope %q", id)
		}
	}
	if err := f.Replace("worker", nil); err != nil {
		t.Fatal(err)
	}
	list := append(servers(), Server{Name: "loading"}, Server{Name: "broken", Tools: []Tool{{Name: "bad\x00name"}}})
	if err := f.Replace("owner", list); err == nil {
		t.Fatal("bad catalog not reported")
	}
	root := testRoot(t, f, "")
	owner := lookup(t, root, "owner")
	worker := lookup(t, root, "worker")
	if listing(t, root) != "owner worker" || listing(t, worker) != "search" || listing(t, owner) != "docs loading local resources search skills tools" {
		t.Fatal("wrong scope contents")
	}
	for _, name := range []string{"..", "owner", "docs", "tools"} {
		if _, errno := worker.Lookup(t.Context(), name, &fuse.EntryOut{}); errno != syscall.ENOENT {
			t.Fatalf("lookup outside scope %q: %v", name, errno)
		}
	}
	old := lookup(t, owner, "tools/only")
	fh, _, errno := old.Open(t.Context(), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if err := f.Replace("owner", []Server{{Name: "local", Tools: []Tool{{Name: "only"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, errno := old.Open(t.Context(), 0); errno != syscall.ESTALE {
		t.Fatalf("stale open: %v", errno)
	}
	if !strings.Contains(string(fh.(contents)), "--server 'docs'") {
		t.Fatal("open handle lost its snapshot")
	}
	fresh := lookup(t, owner, "tools/only")
	if fresh.file.server != "local" || old.StableAttr() == fresh.StableAttr() || owner.StableAttr() != lookup(t, root, "owner").StableAttr() {
		t.Fatal("invalid replacement inodes")
	}
	f.Remove("owner")
	if listing(t, root) != "worker" {
		t.Fatal("scope still visible")
	}
	if _, err := f.root("owner"); err == nil {
		t.Fatal("missing scope became host root")
	}
	if err := f.Replace("owner", servers()); err != nil {
		t.Fatal(err)
	}
	if _, errno := owner.Readdir(t.Context()); errno != syscall.ESTALE {
		t.Fatal("old binding can see new scope")
	}
}

func TestResourceSnapshot(t *testing.T) {
	var reads int
	f := New(Options{ReadResource: func(ctx context.Context, scope, server, uri string) (io.ReadCloser, error) {
		reads++
		if scope != "box" || server != "docs" || uri != "skill://demo/SKILL.md" {
			t.Errorf("wrong route: %s %s %s", scope, server, uri)
		}
		return io.NopCloser(strings.NewReader("hello world")), nil
	}})
	if err := f.Replace("box", servers()); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, f, "box")
	skill := lookup(t, root, "skills/docs:demo")
	if got := listing(t, skill); got != "SKILL.md references" {
		t.Fatal(got)
	}
	file := lookup(t, skill, "SKILL.md")
	var attr fuse.AttrOut
	for n, mode := range map[*node]uint32{skill: syscall.S_IFDIR | 0555, file: syscall.S_IFREG | 0444, lookup(t, root, "search"): syscall.S_IFREG | 0555, lookup(t, root, "tools/only"): syscall.S_IFREG | 0555} {
		if errno := n.Getattr(t.Context(), nil, &attr); errno != 0 || attr.Mode != mode {
			t.Errorf("mode %o, want %o: %v", attr.Mode, mode, errno)
		}
	}
	if reads != 0 {
		t.Fatal("metadata fetched contents")
	}
	fh, flags, errno := file.Open(t.Context(), syscall.O_RDONLY)
	if errno != 0 || flags != fuse.FOPEN_DIRECT_IO {
		t.Fatalf("open: %v, flags %x", errno, flags)
	}
	if errno := file.Getattr(t.Context(), fh, &attr); errno != 0 || attr.Size != 11 {
		t.Fatal("wrong open size")
	}
	f.Remove("box")
	for off, want := range map[int64]string{6: "world", 0: "hello", 10: "d", 20: ""} {
		result, errno := fh.(fs.FileReader).Read(t.Context(), make([]byte, 5), off)
		if errno != 0 {
			t.Fatal(errno)
		}
		data, status := result.Bytes(nil)
		result.Done()
		if status != fuse.OK || string(data) != want {
			t.Errorf("read at %d: got %q %v", off, data, status)
		}
	}
	if reads != 1 {
		t.Fatalf("read %d times", reads)
	}
}

func TestResourceFailures(t *testing.T) {
	f := New(Options{Timeout: time.Millisecond, ReadResource: func(ctx context.Context, _, _, uri string) (io.ReadCloser, error) {
		switch uri {
		case "x://fail":
			return nil, errors.New("server error")
		case "x://slow":
			<-ctx.Done()
			return nil, ctx.Err()
		case "x://broken":
			return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), nil
		case "x://oversize":
			return io.NopCloser(strings.NewReader(strings.Repeat("x", maxResource+1))), nil
		default:
			t.Fatal("unexpected upstream request")
		}
		return nil, nil
	}})
	if err := f.Replace("box", []Server{{Name: "docs", Resources: []Resource{{URI: "x://fail"}, {URI: "x://slow"}, {URI: "x://broken"}, {URI: "x://large", Size: maxResource + 1}, {URI: "x://oversize"}}}}); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, f, "box")
	for _, key := range []string{"fail", "broken", "slow", "large", "oversize"} {
		want := syscall.EIO
		if key == "large" || key == "oversize" {
			want = syscall.EFBIG
			f.timeout = time.Minute
		}
		if _, _, errno := lookup(t, root, "resources/x/"+key).Open(t.Context(), 0); errno != want {
			t.Errorf("%s: %v", key, errno)
		}
	}
}

func TestConcurrentRefresh(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	f := New(Options{ReadResource: func(ctx context.Context, _, _, _ string) (io.ReadCloser, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-resume:
			return io.NopCloser(strings.NewReader("old")), nil
		}
	}})
	if err := f.Replace("box", servers()); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, f, "box")
	file := lookup(t, root, "resources/foo/a/b/docs:c")
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, _, errno := file.Open(t.Context(), 0); errno != syscall.ESTALE {
			t.Errorf("in-flight resource: %v", errno)
		}
	})
	<-started
	if listing(t, lookup(t, root, "local/tools")) != "search" {
		t.Error("blocked peer")
	}
	refreshed := make(chan struct{})
	wg.Go(func() {
		for i := range 100 {
			if err := f.Replace("box", servers()); err != nil {
				t.Error(err)
			}
			if i == 0 {
				close(refreshed)
			}
		}
	})
	for range 100 {
		if !strings.Contains(listing(t, root), "tools") {
			t.Fatal("partial publication")
		}
	}
	<-refreshed
	close(resume)
	wg.Wait()
}

func TestReadOnly(t *testing.T) {
	f := New(Options{})
	if err := f.Replace("id", nil); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, f, "id")
	n := lookup(t, root, "search")
	ctx := t.Context()
	for _, flags := range []uint32{syscall.O_WRONLY, syscall.O_RDWR, syscall.O_TRUNC, syscall.O_CREAT, syscall.O_APPEND} {
		if _, _, errno := n.Open(ctx, flags); errno != syscall.EROFS {
			t.Errorf("open %d: %v", flags, errno)
		}
	}
	_, write := n.Write(ctx, nil, nil, 0)
	_, _, _, create := root.Create(ctx, "a", 0, 0, nil)
	_, mkdir := root.Mkdir(ctx, "a", 0, nil)
	_, mknod := root.Mknod(ctx, "a", 0, 0, nil)
	_, link := root.Link(ctx, n, "a", nil)
	_, symlink := root.Symlink(ctx, "a", "b", nil)
	for _, errno := range []syscall.Errno{write, create, mkdir, mknod, link, symlink, root.Rmdir(ctx, "a"), root.Unlink(ctx, "a"), root.Rename(ctx, "a", root, "b", 0), n.Setattr(ctx, nil, &fuse.SetAttrIn{}, nil), n.Setxattr(ctx, "a", nil, 0), n.Removexattr(ctx, "a"), n.Allocate(ctx, nil, 0, 0, 0)} {
		if errno != syscall.EROFS {
			t.Errorf("mutation returned %v", errno)
		}
	}
}

// Drive the same go-fuse bridge that serves the kernel. In particular, a
// bind mount keeps addressing the old scope node ID after a replacement.
func TestBridgeRefresh(t *testing.T) {
	f := New(Options{})
	if err := f.Replace("box", servers()); err != nil {
		t.Fatal(err)
	}
	root, err := f.root("")
	if err != nil {
		t.Fatal(err)
	}
	raw := fs.NewNodeFS(root, &fs.Options{})
	resolve := func(parent uint64, p string) fuse.EntryOut {
		t.Helper()
		var out fuse.EntryOut
		for part := range strings.SplitSeq(p, "/") {
			out = fuse.EntryOut{}
			if status := raw.Lookup(nil, &fuse.InHeader{NodeId: parent}, part, &out); status != fuse.OK {
				t.Fatalf("lookup %s: %v", part, status)
			}
			if out.EntryTimeout() != 0 || out.AttrTimeout() != 0 {
				t.Fatal("cached metadata")
			}
			parent = out.NodeId
		}
		return out
	}
	box := resolve(1, "box")
	old := resolve(box.NodeId, "tools/only")
	if alias := resolve(box.NodeId, "docs/tools/only"); alias.NodeId != old.NodeId || alias.Nlink != 2 {
		t.Fatalf("alias: %+v, original: %+v", alias, old)
	}
	header := fuse.InHeader{NodeId: old.NodeId}
	var opened fuse.OpenOut
	if status := raw.Open(nil, &fuse.OpenIn{InHeader: header}, &opened); status != fuse.OK {
		t.Fatal(status)
	}
	defer raw.Release(nil, &fuse.ReleaseIn{InHeader: header, Fh: opened.Fh})
	if err := f.Replace("box", []Server{{Name: "new", Tools: []Tool{{Name: "only"}}}}); err != nil {
		t.Fatal(err)
	}
	if next := resolve(box.NodeId, "tools/only"); next.NodeId == old.NodeId || next.Ino == old.Ino {
		t.Fatal("kernel can reuse stale script")
	}
	result, status := raw.Read(nil, &fuse.ReadIn{InHeader: header, Fh: opened.Fh, Size: uint32(old.Size)}, make([]byte, old.Size))
	if status != fuse.OK {
		t.Fatal(status)
	}
	data, status := result.Bytes(nil)
	defer result.Done()
	if status != fuse.OK || !strings.Contains(string(data), "'dyna' 'mcp' invoke --server 'docs' --tool 'only'") {
		t.Fatal("open handle lost original script")
	}
}
