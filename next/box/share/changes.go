package share

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/vfs"
)

// Poll twice a second. Replay overlapping batches so there is no queue per host.
// A new server, a gap longer than the replay window or a watcher failure revokes
// all listings. An old WebDAV server simply doesn't answer this method.
const poll = 500 * time.Millisecond

type changes struct {
	Server string
	Dirs   map[string]bool
}

func serveChanges(ctx context.Context, root, socket, dav string) error {
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer l.Close()
	proxy := shareProxy(func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", dav) }, false)
	defer proxy.Transport.(*http.Transport).CloseIdleConnections()
	watcher, _ := fsnotify.NewWatcher()
	var mu sync.Mutex
	watched := map[string]bool{}
	recent := map[string]time.Time{}
	server := rand.Text()
	if watcher == nil {
		server = ""
	} else {
		defer watcher.Close()
		go func() {
			for {
				select {
				case ev, ok := <-watcher.Events:
					if !ok {
						return
					}
					mu.Lock()
					// Report only directory names, never individual filenames. A burst
					// of thousands of writes to one directory is one invalidation.
					if len(recent) >= 4096 && server != "" {
						clear(recent)
						server = rand.Text()
					}
					recent[filepath.Dir(ev.Name)] = time.Now()
					if ev.Has(fsnotify.Create | fsnotify.Remove | fsnotify.Rename) {
						// The directory's own modification time is in its parent's listing.
						recent[filepath.Dir(filepath.Dir(ev.Name))] = time.Now()
					}
					if watched[ev.Name] && ev.Has(fsnotify.Remove|fsnotify.Rename) {
						recent[ev.Name] = time.Now()
						delete(watched, ev.Name)
						// inotify watches follow inodes, not paths. A moved subtree
						// must get fresh watches when listed under its new name.
						if ev.Has(fsnotify.Rename) && server != "" {
							// A racing listing under the destination name may
							// have borrowed the old watch. Revoke it too.
							server = rand.Text()
							for path := range watched {
								if strings.HasPrefix(path, ev.Name+"/") {
									watcher.Remove(path)
									delete(watched, path)
									recent[path] = time.Now()
								}
							}
						}
					}
					mu.Unlock()
				case <-watcher.Errors:
					mu.Lock()
					server = ""
					mu.Unlock()
					watcher.Close()
					return
				}
			}
		}()
	}
	watch := func(name string) bool {
		resolved, err := filepath.EvalSymlinks(name)
		mu.Lock()
		defer mu.Unlock()
		if server == "" {
			return false
		}
		if err != nil || resolved != name {
			recent[name] = time.Now()
			return false
		}
		if err := watcher.Add(name); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				recent[name] = time.Now()
			} else {
				// Give the watches back: the limit is shared with the user's other programs.
				server = ""
				watcher.Close()
			}
			return false
		}
		watched[name] = true
		return true
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DYNA-CHANGES" {
			mu.Lock()
			batch := changes{Server: server, Dirs: map[string]bool{}}
			for name, at := range recent {
				if time.Since(at) > 4*poll {
					delete(recent, name)
				} else {
					dir, _ := filepath.Rel(root, name)
					batch.Dirs[encoder.OS.ToStandardPath(dir)] = true
				}
			}
			mu.Unlock()
			json.NewEncoder(w).Encode(batch)
			return
		}
		if watcher != nil && r.Method == "PROPFIND" && r.Header.Get("Depth") == "1" {
			dir := strings.Trim(r.URL.Path, "/")
			parts := strings.SplitN(dir, "/", 3)
			if len(parts) >= 2 && parts[1] == "shared" && filepath.IsLocal(dir) && filepath.Clean(dir) == dir {
				// Watch before reading, including the very first listing of a new folder.
				// Don't let an older server-side listing predate its watch.
				name := filepath.Join(root, encoder.OS.FromStandardPath(dir))
				if watch(name) {
					// A host that only lists the parent still sees each child's
					// modification time. Watch one level down, never recursively.
					children, err := os.ReadDir(name)
					if err != nil {
						mu.Lock()
						recent[name] = time.Now()
						mu.Unlock()
					}
					for _, child := range children {
						if child.IsDir() {
							watch(filepath.Join(name, child.Name()))
						}
					}
				}
				if _, e := rc.Calls.Get("vfs/forget").Fn(ctx, rc.Params{"fs": ":local,skip_links:" + root, "file": dir + "/entry"}); e != nil {
					mu.Lock()
					server = ""
					mu.Unlock()
				}
			}
		}
		proxy.ServeHTTP(w, r)
	})
	s := http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	err = s.Serve(l)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Track only directories rclone has actually listed. Mark them before List:
// ForgetPath then waits on the same VFS directory lock as an in-flight read.
type listings struct {
	fs.Fs
	dirs sync.Map
}

func (f *listings) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	f.dirs.Store(dir, time.Now())
	entries, err := f.Fs.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		// The VFS treats a missing directory as an empty one.
		f.dirs.Store(dir, time.Time{})
	}
	return entries, err
}

func (f *listings) follow(ctx context.Context, socket string, root *vfs.Dir) {
	client := http.Client{Timeout: poll, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var server string
	var last time.Time
	for {
		start := time.Now()
		req, _ := http.NewRequestWithContext(ctx, "DYNA-CHANGES", "http://share/", nil)
		resp, err := client.Do(req)
		var batch changes
		if err == nil {
			if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&batch) != nil {
				batch = changes{}
			}
			resp.Body.Close()
		}
		reset := batch.Server != server || time.Since(last) > 4*poll
		server, last = batch.Server, start
		f.dirs.Range(func(key, value any) bool {
			dir := key.(string)
			// Root and the room directories are not watched: they include private data.
			age := time.Since(value.(time.Time))
			short := server == "" || !strings.Contains(dir, "/")
			stale := reset || age >= time.Hour || short && age >= dirCacheTime-poll
			if stale || batch.Dirs[dir] {
				f.dirs.CompareAndDelete(key, value)
				root.ForgetPath(dir+"/entry", fs.EntryObject)
			}
			return true
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
