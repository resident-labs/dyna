package share

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/vfs"
	"golang.org/x/sys/unix"
)

func TestShareMountStaysInMainProcess(t *testing.T) {
	// RCLONE_DAEMON can set the global option before Dyna starts the mount.
	old := mountlib.Opt.Daemon
	defer func() { mountlib.Opt.Daemon = old }()
	mountlib.Opt.Daemon = true
	a, b := shareMountOptions(), shareMountOptions()
	if a.Daemon || b.Daemon || !mountlib.Opt.Daemon || a.DeviceName == b.DeviceName {
		t.Fatal("share must own a fresh foreground mount without changing rclone defaults")
	}
}

func TestNotifyMount(t *testing.T) {
	// Actual kernel IDs and sd_notify datagrams, with just the FUSE row and
	// systemd receiver replaced. No host mount or service needed.
	dir := t.TempDir()
	root := filepath.Join(dir, `test share\rooms`)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	var local, unique unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, root, 0, unix.STATX_MNT_ID_UNIQUE, &unique); err != nil || unique.Mask&unix.STATX_MNT_ID_UNIQUE == 0 {
		t.Skip("kernel lacks non-recycling mount IDs")
	}
	if err := unix.Statx(unix.AT_FDCWD, root, 0, unix.STATX_MNT_ID, &local); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "notify")
	socket, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	const invocation = "123456789abcdef0123456789abcdef0"
	const device = "dyna-share-v1-0123456789abcdef0123456789abcdef"
	point := &mountlib.MountPoint{VFS: &vfs.VFS{}, MountPoint: root, MountOpt: mountlib.Options{DeviceName: device}}
	row := fmt.Sprintf(`%d 10 0:42 / %s/test\040share\134rooms rw shared:1 - fuse.rclone %s rw,user_id=1000`+"\n", local.Mnt_id, dir, device)
	table := filepath.Join(dir, "mountinfo")
	send := func(info, id string, want bool) {
		t.Helper()
		if err := os.WriteFile(table, []byte(info), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("INVOCATION_ID", id)
		t.Setenv("NOTIFY_SOCKET", path)
		notifyMount(point, table)
		if sent := os.Getenv("NOTIFY_SOCKET") == ""; sent != want {
			t.Fatalf("attempted=%v, want %v: %q", sent, want, info)
		}
	}
	point.VFS.Opt.Links = true
	send(row, invocation, false)
	point.VFS.Opt.Links = false
	send(row, invocation+"\nSTATUS=bad", false)
	for _, bad := range []string{"", "9" + row, strings.Replace(row, " / ", " /subtree ", 1), strings.Replace(row, "rooms", "rooms2", 1), strings.Replace(row, "fuse.rclone", "fuse", 1), strings.Replace(row, device, device+"0", 1)} {
		send(bad, invocation, false)
	}
	send(row, invocation, true)
	if err := socket.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [512]byte
	n, _, err := socket.ReadFromUnix(b[:])
	want := fmt.Sprintf("STATUS=dyna-share-v1:%s:%d:%s", invocation, unique.Mnt_id, device)
	if err != nil || string(b[:n]) != want {
		t.Fatalf("got %q, %v; want %q", b[:n], err, want)
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	send(row, invocation, true) // A failed notification must not stop the mount.
}
