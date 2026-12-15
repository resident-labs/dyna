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
	// mcpfsScript serializes daemon health-check and startup under flock ($4/mcpfs-start.lock)
	// using control socket $1, per-box folders dir $2, and binary $3. It checks real HTTP
	// health (GET /v1/health) rather than bare socket presence, and never touches per-box mounts.
	mcpfsScript = mcpfsNeeds + `up() { "$3" mcpfs health --control "$1" >/dev/null 2>&1; }
up "$1" "$2" "$3" && exit 0
mkdir -p -- "$4" && exec 9>"$4/mcpfs-start.lock" && flock 9 || exit 1
up "$1" "$2" "$3" && exit 0
if ! systemctl --user -q is-active dyna-mcpfs.service; then
  mkdir -p -m 0700 -- "$2" "$(dirname -- "$1")" || exit 1
  systemd-run --user --quiet --collect --unit=dyna-mcpfs.service --property=NotifyAccess=main -- "$3" mcpfs mount --control "$1" --sockets "$2" || exit 1
fi
for _ in {1..100}; do up "$1" "$2" "$3" && break; sleep 0.1; done
if ! up "$1" "$2" "$3"; then
  echo "the mcpfs daemon did not become healthy"
  journalctl --user -u dyna-mcpfs.service -n 5 -o cat --no-pager 2>/dev/null
  exit 1
fi
`
	// mcpfsRegisterScript asks the resident daemon to register (or reuse if healthy) scope $3,
	// then verifies Podman's mount namespace sees the actual per-scope FUSE submount $4.
	// The daemon owns mount creation and stale-mount cleanup; the host script never unmounts.
	mcpfsRegisterScript = `"$1" mcpfs register --control "$2" --scope "$3" || exit 1
set -- "$4" "$5"
` + podmanSeesScript

	// mcpfsUnregisterScript delegates scope teardown and directory removal solely to the resident
	// daemon. No host-side rm/unmount fallback runs behind the daemon's back.
	mcpfsUnregisterScript = `"$1" mcpfs unregister --control "$2" --scope "$3"`
)

// EnsureMCPFS brings up the host's dyna-mcpfs.service daemon, or reports why it cannot.
func (h *Host) EnsureMCPFS(ctx context.Context, layout box.Layout) error {
	// One host-side budget covers both health probes, flock and service startup.
	out, err := h.run(ctx, "timeout", "-k", "1", "15", "bash", "-c", mcpfsScript, "dyna-mcpfs", layout.HostMCPControl(), layout.HostMCPSockets(), layout.HostBinary(), layout.HostShareCache())
	var exit remoteExit
	if errors.As(err, &exit) {
		if exit == 124 || exit == 137 {
			return box.ShareDown{Reason: "mcpfs daemon startup timed out after 15s"}
		}
		return box.ShareDown{Reason: strings.TrimSpace(string(out)), Permanent: exit == shareUnmountableStatus}
	}
	return err
}

// RegisterMCPFS registers one box scope with dyna-mcpfs.service (reusing an existing healthy
// registration untouched) and verifies Podman's mount namespace sees the actual FUSE submount.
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

// UnregisterMCPFS asks the resident daemon to retire a box's scope, unmount its submount, and remove its folder.
func (h *Host) UnregisterMCPFS(ctx context.Context, layout box.Layout, id contract.BoxID) error {
	_, err := h.run(ctx, "bash", "-c", mcpfsUnregisterScript, "dyna-mcpfs-unregister", layout.HostBinary(), layout.HostMCPControl(), string(id))
	return err
}
