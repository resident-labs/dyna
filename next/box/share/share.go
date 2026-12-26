// Package share carries every room's shared folder from the engine host to the others, with rclone as a library: the engine
// host serves <Data>/rooms over WebDAV on a Unix socket, and each other host mounts it through a forward of that socket.
package share

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/webdav"
	_ "github.com/rclone/rclone/cmd/mount2"
	"github.com/rclone/rclone/cmd/mountlib"
	_ "github.com/rclone/rclone/cmd/serve/webdav"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/spf13/pflag"
)

const (
	// Fall back to short listings while the server cannot report changes.
	dirCacheTime = 5 * time.Second
	attrTimeout  = time.Second
	// writeBack is how long a closed file waits before it leaves its host, so it is what a dying host can lose.
	writeBack    = 2 * time.Second
	cacheMaxSize = 10 * fs.Gibi
	// serveDirCache is short because boxes on the engine host write past the server, which only learns of a change by listing.
	serveDirCache = time.Second
	// filePerms keeps scripts runnable, as WebDAV carries no file modes.
	filePerms = 0o777
)

func init() {
	// rclone adds its profile and stats flags to the global set, and cobra would show them on every dyna command.
	pflag.CommandLine = pflag.NewFlagSet("dyna", pflag.ContinueOnError)
}

// sharedOnly keeps the rest of a room's data out of what a host can list or read: its transcripts, files and instructions.
func sharedOnly(ctx context.Context) (context.Context, error) {
	only, err := filter.NewFilter(nil)
	if err != nil {
		return nil, err
	}
	if err := only.Add(true, "/*/shared/**"); err != nil {
		return nil, err
	}
	if err := only.Add(false, "/**"); err != nil {
		return nil, err
	}
	return filter.ReplaceConfig(ctx, only), nil
}

// Serve serves each room's shared folder under root on a Unix socket until ctx ends. It leaves symlinks out: following one
// could reach past the rooms.
func Serve(ctx context.Context, root, socket string) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	ctx, err := sharedOnly(ctx)
	if err != nil {
		return err
	}
	dav := filepath.Join(filepath.Dir(socket), ".d"+rand.Text()[:6])
	started, err := rc.Calls.Get("serve/start").Fn(ctx, rc.Params{"type": "webdav", "fs": ":local,skip_links:" + root, "addr": "unix://" + dav, "dir_cache_time": serveDirCache.String()})
	if err != nil {
		return err
	}
	defer rc.Calls.Get("serve/stop").Fn(context.Background(), rc.Params{"id": started["id"]})
	return serveChanges(ctx, root, socket, dav)
}

// Mount mounts the server behind socket at dir and returns when it is unmounted. It needs no server yet: when the socket goes
// away and comes back, as it does when the engine restarts, a request waits for it, and boxes bound to the mount carry on.
func Mount(ctx context.Context, socket, dir, cache string) error {
	if err := config.SetCacheDir(cache); err != nil {
		return err
	}
	local := filepath.Join(cache, "relay.sock")
	if err := relay(ctx, local, socket, holdServer); err != nil {
		return err
	}
	remote, err := webdav.NewFs(ctx, "share", "", configmap.Simple{"url": "http://localhost", "vendor": "rclone", "unix_socket": local})
	if err != nil {
		return err
	}
	method, mount := mountlib.ResolveMountMethod("mount2")
	if mount == nil {
		return fmt.Errorf("no mount method %q", method)
	}
	options := shareMountOptions()
	cached := vfscommon.Opt
	cached.CacheMode = vfscommon.CacheModeFull
	cached.CacheMaxSize = cacheMaxSize
	cached.DirCacheTime = fs.Duration(time.Hour)
	cached.WriteBack = fs.Duration(writeBack)
	cached.FilePerms = filePerms
	watch := &listings{Fs: remote}
	point := mountlib.NewMountPoint(mount, dir, watch, &options, &cached)
	if _, err := point.Mount(); err != nil {
		return err
	}
	root, _ := point.VFS.Root()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watch.follow(ctx, socket, root)
	notifyMount(point, "/proc/self/mountinfo")
	return point.Wait()
}

func shareMountOptions() mountlib.Options {
	options := mountlib.Opt
	options.Daemon = false // The service main process must own the mount, even with RCLONE_DAEMON set.
	var nonce [16]byte
	rand.Read(nonce[:])
	options.DeviceName = fmt.Sprintf("dyna-share-v1-%x", nonce)
	options.AllowOther = true
	options.AttrTimeout = fs.Duration(attrTimeout)
	return options
}
