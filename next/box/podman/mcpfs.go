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
	// mcpfsScript brings up the host's dyna-mcpfs.service mount at $1, sharing the podman namespace lock directory $2
	// with dyna-share.service, using control socket $3, per-box sockets dir $4, and binary $5. Like dyna-share.service,
	// it runs as a systemd user unit so it outlives SSH connections and engine restarts, leaving a running mount untouched
	// on deploy and verifying rootless Podman's mount namespace sees it.
	mcpfsScript = shareNeeds + `up() { mountpoint -q -- "$1" 2>/dev/null && [ -S "$3" ]; }
if ! up "$1" "$2" "$3"; then
  if ! systemctl --user -q is-active dyna-mcpfs.service; then
    fusermount3 -uz -- "$1" 2>/dev/null
    mkdir -p -m 0700 -- "$4" "$(dirname -- "$3")" || exit 1
    mkdir -p -- "$1" "$2" || exit 1
    systemd-run --user --quiet --collect --unit=dyna-mcpfs.service --property=NotifyAccess=main -- "$5" mcpfs mount --dir "$1" --control "$3" --sockets "$4" --allow-other || exit 1
  fi
  for _ in {1..100}; do up "$1" "$2" "$3" && break; sleep 0.1; done
  if ! up "$1" "$2" "$3"; then
    echo "the mcpfs mount did not come up"
    journalctl --user -u dyna-mcpfs.service -n 5 -o cat --no-pager 2>/dev/null
    exit 1
  fi
fi
` + podmanSeesScript

	mcpfsRegisterScript   = `"$1" mcpfs register --control "$2" --scope "$3"`
	mcpfsUnregisterScript = `if [ -S "$2" ]; then "$1" mcpfs unregister --control "$2" --scope "$3"; fi; rm -rf -- "$4"`
)

// EnsureMCPFS brings up the host's dyna-mcpfs.service FUSE mount, or reports why it cannot.
func (h *Host) EnsureMCPFS(ctx context.Context, layout box.Layout) error {
	out, err := h.run(ctx, "bash", "-c", mcpfsScript, "dyna-mcpfs", layout.HostMCPMount(), layout.HostShareCache(), layout.HostMCPControl(), layout.HostMCPSockets(), layout.HostBinary())
	var exit remoteExit
	if errors.As(err, &exit) {
		return box.ShareDown{Reason: strings.TrimSpace(string(out)), Permanent: exit == shareUnmountableStatus}
	}
	return err
}

// RegisterMCPFS registers one box scope with the host's dyna-mcpfs.service before container creation/start
// so /box/mcp/<box> and /run/dyna/mcpfs/mcpfs.sock exist before Podman binds them.
func (h *Host) RegisterMCPFS(ctx context.Context, layout box.Layout, id contract.BoxID) error {
	out, err := h.run(ctx, "bash", "-c", mcpfsRegisterScript, "dyna-mcpfs-register", layout.HostBinary(), layout.HostMCPControl(), string(id))
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("mcpfs register %s: %s", id, msg)
		}
		return fmt.Errorf("mcpfs register %s: %w", id, err)
	}
	return nil
}

// UnregisterMCPFS retires a box's mcpfs scope and cleans up its per-box socket folder.
func (h *Host) UnregisterMCPFS(ctx context.Context, layout box.Layout, id contract.BoxID) error {
	_, err := h.run(ctx, "bash", "-c", mcpfsUnregisterScript, "dyna-mcpfs-unregister", layout.HostBinary(), layout.HostMCPControl(), string(id), layout.HostMCPSocketFolder(id))
	return err
}
