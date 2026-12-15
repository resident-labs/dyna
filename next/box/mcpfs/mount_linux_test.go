package mcpfs

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestMount(t *testing.T) {
	device, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("FUSE device unavailable: %v", err)
	}
	device.Close()
	if _, err := exec.LookPath("fusermount3"); err != nil {
		t.Skip(err)
	}
	for name, id := range map[string]string{"scoped": "", "direct": "box"} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			f := New(Options{Driver: driver(t), ReadResource: func(ctx context.Context, scope, server, uri string) (io.ReadCloser, error) {
				calls.Add(1)
				return io.NopCloser(strings.NewReader(scope + " " + server + " " + uri)), nil
			}})
			if err := f.Replace("box", servers()); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			mount, err := f.Mount(dir, id)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := mount.Unmount(); err != nil {
					t.Error(err)
				}
			})
			if id == "" {
				dir = filepath.Join(dir, "box")
			}
			file := filepath.Join(dir, "resources/foo/a/b/docs:c")
			if _, err := os.ReadDir(filepath.Dir(file)); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0444 || info.Size() != 0 || calls.Load() != 0 {
				t.Fatalf("metadata: %v %v, calls %d", info, err, calls.Load())
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "box docs foo://a/b/c" || calls.Load() != 1 {
				t.Fatalf("read: %s %v, calls %d", data, err, calls.Load())
			}
			if info, err := os.Stat(filepath.Join(dir, "docs/resources/foo/a/b/c")); err != nil || info.Size() != int64(len("box docs foo://a/b/c")) || info.ModTime().Unix() == 0 {
				t.Fatalf("alias after close: %v %v", info, err)
			}
			cwd, err := os.Open(filepath.Dir(file))
			if err != nil {
				t.Fatal(err)
			}
			list := servers()
			list[1].Resources = append(list[1].Resources, Resource{URI: "foo://a/b/fresh"})
			if err := f.Replace("box", list); err != nil {
				t.Fatal(err)
			}
			for _, child := range []string{"docs:c", "fresh"} {
				fd, err := syscall.Openat(int(cwd.Fd()), child, syscall.O_RDONLY, 0)
				if err != nil {
					t.Errorf("openat %s after sibling refresh: %v", child, err)
				} else {
					syscall.Close(fd)
				}
			}
			cwd.Close()
			tool := filepath.Join(dir, "tools/only")
			if got := call(t, tool, ""); got.Server != "docs" || got.Tool != "only" {
				t.Fatal(got)
			}
			if got := run(t, filepath.Join(dir, "search"), 0, "", "--tools", "search"); got != "tools/docs:search\ntools/local:search\n" {
				t.Fatal(got)
			}
			if err := os.WriteFile(tool, []byte("bad"), 0644); !errors.Is(err, syscall.EROFS) {
				t.Errorf("write: %v", err)
			}
			if err := os.Mkdir(filepath.Join(dir, "new"), 0755); !errors.Is(err, syscall.EROFS) {
				t.Errorf("mkdir: %v", err)
			}
			if err := f.Replace("box", []Server{{Name: "new", Tools: []Tool{{Name: "only"}}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale file: %v", err)
			}
			if got := call(t, tool, ""); got.Server != "new" {
				t.Fatalf("old script: %+v", got)
			}
		})
	}
}
