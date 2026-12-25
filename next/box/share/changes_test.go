package share

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/resident-labs/dyna/harness/testutil"
)

func testShare(t *testing.T) (string, string, fs.Fs, func() changes) {
	t.Helper()
	root := t.TempDir()
	socket := filepath.Join(t.TempDir(), "dav")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, root, socket) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	testutil.Eventually(t, 5*time.Second, "share server", func() bool { _, err := os.Stat(socket); return err == nil })
	remote, err := webdav.NewFs(ctx, "share", "", configmap.Simple{"url": "http://localhost", "vendor": "rclone", "unix_socket": socket})
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	t.Cleanup(client.CloseIdleConnections)
	read := func() changes {
		req, _ := http.NewRequestWithContext(ctx, "DYNA-CHANGES", "http://share/", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var c changes
		if err := json.NewDecoder(resp.Body).Decode(&c); err != nil || c.Server == "" {
			t.Fatalf("changes: %+v %v", c, err)
		}
		return c
	}
	return root, socket, remote, read
}

func TestDirectChanges(t *testing.T) {
	root, _, remote, read := testShare(t)
	ctx := t.Context()
	const shared = "room/shared"
	const old = shared + "/tree"
	const nested = old + "/nested"
	if err := os.MkdirAll(filepath.Join(root, nested), 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{shared, old, nested} {
		if _, err := remote.List(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	before := read()
	for i := range 1000 {
		if err := os.WriteFile(filepath.Join(root, nested, fmt.Sprint(i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	testutil.Eventually(t, time.Second, "one notice each for the directory and its parent", func() bool { c := read(); return len(c.Dirs) == 2 && c.Dirs[nested] && c.Dirs[old] })
	if err := os.Rename(filepath.Join(root, old), filepath.Join(root, shared, "moved")); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, time.Second, "revoke watches on a moved tree", func() bool { return read().Server != before.Server })
	if _, err := remote.List(ctx, shared); err != nil {
		t.Fatal(err)
	}
	const moved = shared + "/moved/nested"
	if _, err := remote.List(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, moved, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, moved, "new/file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, time.Second, "notice at the new path", func() bool { return read().Dirs[moved] })
	if _, err := remote.List(ctx, moved); err != nil {
		t.Fatal(err)
	}
	entries, err := remote.List(ctx, moved+"/new")
	if err != nil || len(entries) != 1 {
		t.Fatalf("first listing: %v %v", entries, err)
	}
}

func TestListingInvalidation(t *testing.T) {
	var mode atomic.Int32
	_, socket, _ := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			json.NewEncoder(w).Encode(changes{Server: "one"})
		case 1:
			json.NewEncoder(w).Encode(changes{Server: "one", Dirs: map[string]bool{"room/shared": true}})
		case 2:
			json.NewEncoder(w).Encode(changes{}) // watcher overflow or exhaustion
		case 3:
			w.WriteHeader(http.StatusMethodNotAllowed) // old server
		}
	}))
	ctx, cancel := context.WithCancel(t.Context())
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "room/shared"), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := local.NewFs(ctx, "local", dir, configmap.Simple{})
	if err != nil {
		t.Fatal(err)
	}
	cache := &listings{Fs: f}
	opt := vfscommon.Opt
	opt.DirCacheTime = fs.Duration(time.Hour)
	tree := vfs.New(ctx, cache, &opt)
	defer tree.Shutdown()
	root, _ := tree.Root()
	done := make(chan struct{})
	defer cancel()
	for i := range 4 {
		name := fmt.Sprintf("room/shared/file%d", i)
		if _, err := tree.Stat(name); err == nil {
			t.Fatal("unexpected file")
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			go func() { defer close(done); cache.follow(ctx, socket, root) }()
			defer func() { cancel(); <-done }()
		}
		mode.Store(int32(i))
		if i == 3 {
			cache.dirs.Store("room/shared", time.Now().Add(-dirCacheTime))
		}
		testutil.Eventually(t, 3*poll, fmt.Sprintf("refresh in mode %d", i), func() bool { _, err := tree.Stat(name); return err == nil })
	}
}

func TestUnlistedChildTime(t *testing.T) {
	root, socket, remote, _ := testShare(t)
	const child = "room/shared/child"
	dir := filepath.Join(root, child)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dir, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cache := &listings{Fs: remote}
	opt := vfscommon.Opt
	opt.DirCacheTime = fs.Duration(time.Hour)
	tree := vfs.New(ctx, cache, &opt)
	defer tree.Shutdown()
	top, _ := tree.Root()
	done := make(chan struct{})
	cache.dirs.Store("initial", time.Now())
	go func() { defer close(done); cache.follow(ctx, socket, top) }()
	defer func() { cancel(); <-done }()
	// Let the initial server handshake flush an unrelated listing first.
	testutil.Eventually(t, 3*poll, "initial handshake", func() bool { _, ok := cache.dirs.Load("initial"); return !ok })
	node, err := tree.Stat(child)
	if err != nil || !node.ModTime().Equal(yesterday) {
		t.Fatalf("initial time: %v %v", node, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, dirCacheTime, "child time in parent listing", func() bool {
		node, err := tree.Stat(child)
		return err == nil && node.ModTime().After(yesterday)
	})
}

func TestUnreadableDirectoryDoesNotDisableNotices(t *testing.T) {
	root, _, remote, read := testShare(t)
	const dir = "room/shared/private"
	path := filepath.Join(root, dir)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0700)
	if _, err := os.ReadDir(path); err == nil {
		t.Skip("test user can read mode 000 directories")
	}
	before := read()
	_, _ = remote.List(t.Context(), dir)
	if _, err := remote.List(t.Context(), "room/shared"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "room/shared/new"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, time.Second, "notices continue for readable directories", func() bool {
		c := read()
		return c.Server == before.Server && c.Dirs["room/shared"]
	})
}
