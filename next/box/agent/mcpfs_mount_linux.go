//go:build linux

package agent

import "golang.org/x/sys/unix"

// isReadOnlyFUSEMount positively verifies that treeDir is a live read-only FUSE mount
// on a distinct device from parentDir (failing on ordinary directories, writable mounts,
// or disconnected ENOTCONN mounts without performing any write probe).
func isReadOnlyFUSEMount(parentDir, treeDir string) bool {
	var parent, tree unix.Stat_t
	var fs unix.Statfs_t
	if unix.Lstat(parentDir, &parent) != nil ||
		unix.Lstat(treeDir, &tree) != nil ||
		tree.Mode&unix.S_IFMT != unix.S_IFDIR ||
		tree.Dev == parent.Dev ||
		unix.Statfs(treeDir, &fs) != nil ||
		fs.Type != unix.FUSE_SUPER_MAGIC ||
		fs.Flags&unix.ST_RDONLY == 0 {
		return false
	}
	return true
}
