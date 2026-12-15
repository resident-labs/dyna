package podman

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

const (
	// mcpfsNeeds checks FUSE prerequisites for per-box isolated mcpfs submounts.
	// Unlike dyna-share.service, per-box submounts recursively bound into rootless
	// --userns=keep-id:uid=1000,gid=1000 containers do NOT require user_allow_other in /etc/fuse.conf.
	mcpfsNeeds = `[ -c /dev/fuse ] || { echo "/dev/fuse is missing"; exit 1; }
command -v fusermount3 >/dev/null || { echo "fusermount3 is missing: install fuse3"; exit 1; }
[ "$EUID" = 0 ] || [ -u "$(command -v fusermount3)" ] || { echo "fusermount3 is not setuid, so FUSE mounts fail with Operation not permitted"; exit 2; }
`
	// mcpfsScript brings up the host's dyna-mcpfs.service daemon using control socket $1,
	// per-box sockets/trees dir $2, and binary $3. Per-box single-scope FUSE submounts are
	// mounted under $2/<box>/tree on registration (no host-wide FUSE root and no --allow-other).
	mcpfsScript = mcpfsNeeds + `up() { [ -S "$1" ]; }
if ! up "$1"; then
  if ! systemctl --user -q is-active dyna-mcpfs.service; then
    mkdir -p -m 0700 -- "$2" "$(dirname -- "$1")" || exit 1
    systemd-run --user --quiet --collect --unit=dyna-mcpfs.service --property=NotifyAccess=main -- "$3" mcpfs mount --control "$1" --sockets "$2" || exit 1
  fi
  for _ in {1..100}; do up "$1" && break; sleep 0.1; done
  if ! up "$1"; then
    echo "the mcpfs daemon did not come up"
    journalctl --user -u dyna-mcpfs.service -n 5 -o cat --no-pager 2>/dev/null
    exit 1
  fi
fi
`
	// mcpfsRegisterScript cleans up any stale mountpoint from an earlier crashed daemon,
	// registers one box scope ($3) with dyna-mcpfs.service ($2) mounting its isolated per-box
	// FUSE submount at $4, then verifies Podman's mount namespace sees that actual FUSE submount.
	mcpfsRegisterScript = `fusermount3 -uz -- "$4" 2>/dev/null || true
"$1" mcpfs register --control "$2" --scope "$3" || exit 1
set -- "$4" "$5"
` + podmanSeesScript

	mcpfsUnregisterScript = `if [ -S "$2" ]; then "$1" mcpfs unregister --control "$2" --scope "$3"; fi
fusermount3 -uz -- "$5" 2>/dev/null || true
rm -rf -- "$4"
`
)

// EnsureMCPFS brings up the host's dyna-mcpfs.service daemon, or reports why it cannot.
func (h *Host) EnsureMCPFS(ctx context.Context, layout box.Layout) error {
	out, err := h.run(ctx, "bash", "-c", mcpfsScript, "dyna-mcpfs", layout.HostMCPControl(), layout.HostMCPSockets(), layout.HostBinary())
	var exit remoteExit
	if errors.As(err, &exit) {
		return box.ShareDown{Reason: strings.TrimSpace(string(out)), Permanent: exit == shareUnmountableStatus}
	}
	return err
}

// RegisterMCPFS registers one box scope with dyna-mcpfs.service, mounts its isolated single-scope
// FUSE submount at <HostMCPSocketFolder(id)>/tree, and verifies Podman's mount namespace sees that
// actual FUSE submount before container creation.
func (h *Host) RegisterMCPFS(ctx context.Context, layout box.Layout, id contract.BoxID) error {
	out, err := h.run(ctx, "bash", "-c", mcpfsRegisterScript, "dyna-mcpfs-register", layout.HostBinary(), layout.HostMCPControl(), string(id), layout.HostMCPTreeMount(id), layout.HostShareCache())
	var exit remoteExit
	if errors.As(err, &exit) {
		return box.ShareDown{Reason: strings.TrimSpace(string(out)), Permanent: exit == shareUnmountableStatus}
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("mcpfs register %s: %s", id, msg)
		}
		return fmt.Errorf("mcpfs register %s: %w", id, err)
	}
	return nil
}

// UnregisterMCPFS retires a box's mcpfs scope, unmounts its isolated FUSE submount, and cleans up its folder.
func (h *Host) UnregisterMCPFS(ctx context.Context, layout box.Layout, id contract.BoxID) error {
	_, err := h.run(ctx, "bash", "-c", mcpfsUnregisterScript, "dyna-mcpfs-unregister", layout.HostBinary(), layout.HostMCPControl(), string(id), layout.HostMCPSocketFolder(id), layout.HostMCPTreeMount(id))
	return err
}
