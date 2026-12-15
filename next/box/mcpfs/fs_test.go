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
	"golang.org/x/sync/semaphore"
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
	if !strings.Contains(string(fh.(*handle).data), "--server 'docs'") {
		t.Fatal("open handle lost its snapshot")
	}
	fresh := lookup(t, owner, "tools/only")
	if fresh.current().server != "local" || old.StableAttr() == fresh.StableAttr() || owner.StableAttr() != lookup(t, root, "owner").StableAttr() {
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
	f := New(Options{ReadResource: func(ctx context.Context, scope, server, _, uri string) (io.ReadCloser, error) {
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
	defer fh.(*handle).Release(t.Context())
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
	f := New(Options{Timeout: time.Millisecond, ReadResource: func(ctx context.Context, _, _, _, uri string) (io.ReadCloser, error) {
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
	f := New(Options{ReadResource: func(ctx context.Context, _, _, _, _ string) (io.ReadCloser, error) {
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
		fh, _, errno := file.Open(t.Context(), 0)
		if errno != 0 {
			t.Errorf("in-flight resource: %v", errno)
			return
		}
		fh.(*handle).Release(t.Context())
	})
	<-started
	if listing(t, lookup(t, root, "local/tools")) != "search" {
		t.Error("blocked peer")
	}
	skill := lookup(t, root, "skills/docs:demo")
	cwd := lookup(t, root, "docs/resources/foo/a/b")
	merged := lookup(t, root, "tools")
	refreshed := make(chan struct{})
	wg.Go(func() {
		for i := range 100 {
			list := servers()
			if i%2 == 0 {
				list[1].Tools = append(list[1].Tools, Tool{Name: "added"})
			}
			if err := f.Replace("box", list); err != nil {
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
	if cwd.StableAttr() != lookup(t, root, "docs/resources/foo/a/b").StableAttr() || listing(t, cwd) != "c one" {
		t.Fatal("sibling update invalidated docs cwd")
	}
	if merged.StableAttr() != lookup(t, root, "tools").StableAttr() || listing(t, merged) != "docs:search local:search only" {
		t.Fatal("sibling update invalidated merged cwd")
	}
	if err := f.Replace("box", servers()[:1]); err != nil {
		t.Fatal(err)
	}
	if skill.StableAttr() != lookup(t, root, "skills/demo").StableAttr() || listing(t, skill) != "SKILL.md references" {
		t.Fatal("removing a collision invalidated the remaining skill cwd")
	}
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

func TestResourceBudgetAndRelease(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	reads := 0
	f := New(Options{ReadResource: func(ctx context.Context, scope, _, _, _ string) (io.ReadCloser, error) {
		reads++
		if reads == 1 {
			close(started)
			<-resume
		}
		if reads == 2 {
			return nil, io.ErrUnexpectedEOF
		}
		return io.NopCloser(strings.NewReader("payload")), nil
	}})
	// A single reservation lets us check both in-flight and retained bytes
	// without allocating hundreds of MiB in a unit test.
	f.memory = semaphore.NewWeighted(readReservation)
	for _, id := range []string{"one", "two"} {
		if err := f.Replace(id, servers()); err != nil {
			t.Fatal(err)
		}
	}
	root := testRoot(t, f, "")
	a := lookup(t, root, "one/resources/foo/a/b/docs:c")
	b := lookup(t, root, "two/resources/foo/a/b/docs:c")
	opened := make(chan fs.FileHandle)
	go func() {
		fh, _, errno := a.Open(t.Context(), 0)
		if errno != 0 {
			t.Error(errno)
		}
		opened <- fh
	}()
	<-started
	if _, _, errno := b.Open(t.Context(), 0); errno != syscall.EBUSY {
		t.Errorf("in-flight admission: %v", errno)
	}
	if got := listing(t, lookup(t, root, "two/docs/tools")); got != "only search" {
		t.Errorf("unrelated directory: %q", got)
	}
	close(resume)
	h := (<-opened).(*handle)
	if _, _, errno := b.Open(t.Context(), 0); errno != syscall.EBUSY {
		t.Errorf("retained bytes not charged: %v", errno)
	}
	if errno := h.Release(t.Context()); errno != 0 || h.data != nil {
		t.Fatal("closed handle retained payload")
	}
	if _, _, errno := b.Open(t.Context(), 0); errno != syscall.EIO {
		t.Fatalf("expected upstream error after release: %v", errno)
	}
	fh, _, errno := b.Open(t.Context(), 0)
	if errno != 0 {
		t.Fatalf("failed open leaked budget: %v", errno)
	}
	fh.(fs.FileReleaser).Release(t.Context())
	if reads != 3 || !f.memory.TryAcquire(readReservation) {
		t.Fatal("busy request reached server or budget leaked")
	}
}

func TestRevokeDuringOpen(t *testing.T) {
	for _, op := range []string{"remove", "revoke URI", "change definition", "rebind", "scope reuse"} {
		t.Run(op, func(t *testing.T) {
			started, resume := make(chan struct{}), make(chan struct{})
			f := New(Options{ReadResource: func(ctx context.Context, _, _, _, _ string) (io.ReadCloser, error) {
				close(started)
				<-resume
				return io.NopCloser(strings.NewReader("old")), nil
			}})
			if err := f.Replace("box", servers()); err != nil {
				t.Fatal(err)
			}
			root := testRoot(t, f, "box")
			dir := lookup(t, root, "docs/resources/foo/a/b")
			file := lookup(t, dir, "c")
			result := make(chan syscall.Errno)
			go func() { _, _, errno := file.Open(t.Context(), 0); result <- errno }()
			<-started
			list := servers()
			switch op {
			case "remove":
				list = list[1:]
			case "revoke URI":
				list[0].Resources = list[0].Resources[1:]
			case "change definition":
				list[0].Tools[0].Description = "different"
			case "rebind":
				list[0].Binding = "new-instance"
			case "scope reuse":
				f.Remove("box")
			}
			if err := f.Replace("box", list); err != nil {
				t.Fatal(err)
			}
			// Restoring the same metadata must not resurrect the old inode.
			if err := f.Replace("box", servers()); err != nil {
				t.Fatal(err)
			}
			close(resume)
			if errno := <-result; errno != syscall.ESTALE {
				t.Fatalf("in-flight open returned %v", errno)
			}
			if _, errno := dir.Readdir(t.Context()); errno != syscall.ESTALE {
				t.Fatalf("old cwd returned %v", errno)
			}
			if _, _, errno := file.Open(t.Context(), 0); errno != syscall.ESTALE {
				t.Fatalf("old file returned %v", errno)
			}
		})
	}
}

func TestObservedMetadata(t *testing.T) {
	text := "hello"
	f := New(Options{ReadResource: func(ctx context.Context, _, _, _, _ string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(text)), nil
	}})
	if err := f.Replace("box", servers()); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, f, "box")
	file := lookup(t, root, "skills/docs:demo/SKILL.md")
	alias := lookup(t, root, "docs/resources/skill/demo/SKILL.md")
	read := func() time.Time {
		t.Helper()
		fh, _, errno := file.Open(t.Context(), 0)
		if errno != 0 {
			t.Fatal(errno)
		}
		fh.(fs.FileReleaser).Release(t.Context())
		var a fuse.AttrOut
		if errno := alias.Getattr(t.Context(), nil, &a); errno != 0 || a.Size != uint64(len(text)) || a.Mtime == 0 {
			t.Fatalf("stat after close: %+v %v", a.Attr, errno)
		}
		return a.ModTime()
	}
	first := read()
	original := lookup(t, root, "skills/docs:demo/SKILL.md")
	open, _, errno := original.Open(t.Context(), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer open.(fs.FileReleaser).Release(t.Context())
	if err := f.Replace("box", servers()); err != nil {
		t.Fatal(err)
	}
	if next := read(); next != first {
		t.Error("same bytes changed mtime")
	}
	text = "world"
	second := read()
	if !second.After(first) {
		t.Error("same-size change missed")
	}
	text = ""
	if next := read(); !next.After(second) {
		t.Error("empty content missed")
	}
	var attr fuse.AttrOut
	if errno := original.Getattr(t.Context(), open, &attr); errno != 0 || attr.Size != 5 || attr.ModTime() != first {
		t.Fatalf("open snapshot attributes: %+v %v", attr.Attr, errno)
	}
	latest := lookup(t, root, "docs/resources/skill/demo/SKILL.md").StableAttr()
	if old := original.StableAttr(); old.Ino != latest.Ino || old.Gen == latest.Gen {
		t.Fatalf("snapshot identity: %+v -> %+v", old, latest)
	}
}
