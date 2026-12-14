package share

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/rclone/rclone/cmd/mountlib"
	"golang.org/x/sys/unix"
)

// Only this service's MainPID can set StatusText. Report the actual VFS
// (global rclone config can enable links) and the kernel's non-recycling ID,
// never a path or the reusable ID in mountinfo. Failure to publish keeps the
// mount serving its users but leaves it ineligible for cold verification.
func notifyMount(point *mountlib.MountPoint, mountinfo string) {
	dir := point.MountPoint
	invocation := os.Getenv("INVOCATION_ID")
	if point.VFS.Opt.Links || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(invocation) {
		return
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return
	}
	defer unix.Close(fd)
	const flags = unix.AT_EMPTY_PATH | unix.AT_NO_AUTOMOUNT | unix.AT_STATX_DONT_SYNC
	var local, unique unix.Statx_t
	if unix.Statx(fd, "", flags, unix.STATX_MNT_ID, &local) != nil || local.Mask&unix.STATX_MNT_ID == 0 ||
		unix.Statx(fd, "", flags, unix.STATX_MNT_ID_UNIQUE, &unique) != nil || unique.Mask&unix.STATX_MNT_ID_UNIQUE == 0 {
		return
	}
	info, err := os.ReadFile(mountinfo)
	if err != nil || !mountedShare(string(info), dir, point.MountOpt.DeviceName, local.Mnt_id) {
		return
	}
	_, _ = daemon.SdNotify(true, fmt.Sprintf("STATUS=dyna-share-v1:%s:%d:%s", invocation, unique.Mnt_id, point.MountOpt.DeviceName))
}

// Match the pinned root, not another mount which happens to have the same
// pathname. The fresh device name ties the visible filesystem to mount2.
func mountedShare(info, dir, device string, id uint64) bool {
	path := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(dir)
	prefix := strconv.FormatUint(id, 10) + " "
	for line := range strings.Lines(info) {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		fields := strings.Split(line, " ")
		n := len(fields)
		return n >= 10 && fields[3] == "/" && fields[4] == path && fields[n-4] == "-" && fields[n-3] == "fuse.rclone" && fields[n-2] == device
	}
	return false
}
