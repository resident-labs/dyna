package mcpfs

import (
	"bufio"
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
	"time"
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
			var calls, snapshots atomic.Int32
			f := New(Options{Driver: driver(t), ReadResource: func(ctx context.Context, scope, server, _, uri string) (io.ReadCloser, error) {
				calls.Add(1)
				if uri == "foo://a/b/one" {
					data := "abc"
					if snapshots.Add(1) > 1 {
						data = "abcdef"
					}
					return io.NopCloser(strings.NewReader(data)), nil
				}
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
			t.Run("open snapshots", func(t *testing.T) {
				path := filepath.Join(filepath.Dir(file), "one")
				first, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "abcdef" {
					t.Errorf("second: %q, %v", data, err)
				}
				checkPath := func() {
					t.Helper()
					if info, err := os.Stat(path); err != nil || info.Size() != 6 {
						t.Errorf("path stat: %v, %v", info, err)
					}
				}
				checkPath()
				if info, err := first.Stat(); err != nil || info.Size() != 3 {
					t.Errorf("first fstat: %v %v", info, err)
				}
				if pos, err := first.Seek(-1, io.SeekEnd); err != nil || pos != 2 {
					t.Errorf("first seek: %d, %v", pos, err)
				}
				if data, err := io.ReadAll(first); err != nil || string(data) != "c" {
					t.Errorf("first read: %q, %v", data, err)
				}
				checkPath()
				if err := first.Close(); err != nil {
					t.Fatal(err)
				}
				checkPath()
			})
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

// On a host whose / is private, Podman's mount namespace keeps its own copy of a
// box's mount, so the host's unmount does not end the FUSE connection.
func TestUnregisterEndsMountHeldByAnotherNamespace(t *testing.T) {
	device, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("FUSE device unavailable: %v", err)
	}
	device.Close()
	for _, bin := range []string{"fusermount3", "unshare"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(err)
		}
	}
	d := NewDaemon(DaemonConfig{SocketsDir: t.TempDir()})
	t.Cleanup(d.closeAllBoxes)
	if _, err := d.RegisterScope("box_a"); err != nil {
		t.Fatal(err)
	}
	holder := exec.Command("unshare", "--user", "--map-root-user", "--mount", "--propagation", "private", "sh", "-c", "echo held; exec cat")
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		_ = holder.Wait()
	})
	if held, _ := bufio.NewReader(stdout).ReadString('\n'); held != "held\n" {
		t.Skip("cannot create a user and mount namespace")
	}

	done := make(chan error, 1)
	go func() {
		if err := d.UnregisterScope("box_a"); err != nil {
			done <- err
			return
		}
		_, err := d.RegisterScope("box_b")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closing one box blocked the next one")
	}
}

// The kernel reuses a removed mount's connection number for the next mount.
func TestClosingRemovedMountLeavesItsSuccessor(t *testing.T) {
	device, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("FUSE device unavailable: %v", err)
	}
	device.Close()
	if _, err := exec.LookPath("fusermount3"); err != nil {
		t.Skip(err)
	}
	sockets := t.TempDir()
	d := NewDaemon(DaemonConfig{SocketsDir: sockets})
	t.Cleanup(d.closeAllBoxes)
	if _, err := d.RegisterScope("box_a"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("fusermount3", "-u", filepath.Join(sockets, "box_a", "tree")).CombinedOutput(); err != nil {
		t.Fatalf("unmount box_a: %v: %s", err, out)
	}
	if _, err := d.RegisterScope("box_b"); err != nil {
		t.Fatal(err)
	}
	if err := d.UnregisterScope("box_a"); err != nil {
		t.Fatal(err)
	}
	if !d.boxes["box_b"].healthy(false) {
		t.Fatal("closing box_a ended box_b's mount")
	}
}
