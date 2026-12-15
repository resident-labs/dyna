package provider

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"github.com/resident-labs/dyna/box"
	"golang.org/x/sys/unix"
)

// ScratchDir is the only writable host bind. /tmp remains the small, private
// tmpfs for the manager's control socket and non-worker temporary files.
const ScratchDir = "/scratch"

// CheckScratchDisk is the read-only upgrade preflight. A probe of the
// parent is sufficient before the first scratch directory exists.
func CheckScratchDisk(dir string) error {
	var disk unix.Statfs_t
	if unix.Statfs(dir, &disk) != nil || !scratchDisk(disk) || unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return errors.New("provider scratch needs a writable disk under host data")
	}
	if !hasDiskReserve(disk) {
		return errors.New("free disk space or inodes on the provider host before upgrading")
	}
	return nil
}

func scratchDisk(disk unix.Statfs_t) bool {
	return disk.Type != unix.TMPFS_MAGIC && disk.Type != unix.RAMFS_MAGIC && disk.Flags&unix.ST_RDONLY == 0
}

// Verify the actual mount before publishing the boot socket. In particular,
// a restart of an old container must never adopt its populated scratch tree.
func checkScratch() error {
	const flags = unix.ST_NODEV | unix.ST_NOSUID
	var disk unix.Statfs_t
	info, err := os.Lstat(ScratchDir)
	if err != nil || info.Mode() != os.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) ||
		unix.Statfs(ScratchDir, &disk) != nil || !scratchDisk(disk) || disk.Flags&flags != flags {
		return errors.New("missing or unsafe provider scratch mount")
	}
	entries, err := os.ReadDir(ScratchDir)
	if err != nil || len(entries) != 0 {
		return errors.New("expected empty provider scratch")
	}
	probe, err := os.MkdirTemp(ScratchDir, ".probe-")
	if err != nil || os.Remove(probe) != nil {
		return errors.New("provider scratch unavailable")
	}
	return nil
}

type scratch struct {
	dir          string
	bytes, files int64
}

func (b Budget) scratch() scratch {
	return scratch{dir: ScratchDir, bytes: int64(b) * 2 * box.GiB, files: int64(b) * 65536}
}

// Keep an eighth free on small filesystems. Btrfs has no fixed inode
// pool and reports zero for both Files and Ffree.
func hasDiskReserve(disk unix.Statfs_t) bool {
	return disk.Bavail > min(disk.Blocks/8, (16<<30)/uint64(disk.Bsize)) &&
		(disk.Files == 0 || disk.Ffree > min(disk.Files/8, 65536))
}

// Disk is shared, not reserved. Check free space for every worker start,
// including a resume. Only new HOMEs must also fit the activation budget:
// existing conversations can still resume and finish under local pressure.
func (s scratch) admits(fresh bool) bool {
	var disk unix.Statfs_t
	if unix.Statfs(s.dir, &disk) != nil || !hasDiskReserve(disk) {
		return false
	}
	if !fresh {
		return true
	}
	// Count allocated blocks and inodes (including parked and unjoined workers),
	// not logical file sizes. Active workers may rename or unlink during a walk.
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return false
	}
	defer root.Close()
	links := make(map[uint64]bool)
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		var info os.FileInfo
		if err == nil {
			info, err = d.Info()
		}
		if path != "." && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() && st.Nlink > 1 {
			if links[st.Ino] {
				return nil
			}
			links[st.Ino] = true
		}
		s.bytes -= st.Blocks * 512
		s.files--
		if s.bytes <= 0 || s.files <= 0 {
			return syscall.ENOSPC
		}
		return nil
	})
	return err == nil
}
