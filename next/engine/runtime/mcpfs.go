package runtime

import (
	"context"
	"errors"
	"log"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
)

// mcpfsReady ensures dyna-mcpfs.service is running on the compute host, registers id's isolated
// scope + per-box FUSE submount, and verifies Podman's mount namespace sees that actual FUSE submount.
func (b *Boxes) mcpfsReady(ctx context.Context, name contract.HostName, id contract.BoxID) error {
	h, err := b.host(ctx, name)
	if err != nil {
		return err
	}
	if err := b.installHost(ctx, name); err != nil {
		return err
	}
	if err = h.EnsureMCPFS(ctx, b.Layout); err == nil {
		err = h.RegisterMCPFS(ctx, b.Layout, id)
	}
	var down box.ShareDown
	if errors.As(err, &down) {
		down.Host = string(name)
		down.Reason = "/box/mcp requires dyna-mcpfs and a read-only FUSE mount: " + down.Reason
		return down
	}
	return err
}

// mcpfsMounts prepares the host's per-box isolated mcpfs folder (containing mcpfs.sock and the
// single-scope FUSE submount tree/) and returns one recursive read-only bind mount at /run/dyna/mcpfs.
// Inside the box, box-agent links /box/mcp -> /run/dyna/mcpfs/tree so rootless --userns=keep-id
// containers read and execute the FUSE tree without requiring user_allow_other on the host.
func (b *Boxes) mcpfsMounts(ctx context.Context, name contract.HostName, id contract.BoxID) ([]box.Mount, error) {
	if err := b.mcpfsReady(ctx, name, id); err != nil {
		return nil, err
	}
	return []box.Mount{
		{
			HostPath:      b.Layout.HostMCPSocketFolder(id),
			BoxPath:       "/run/dyna/mcpfs",
			ReadOnly:      true,
			RecursiveBind: true,
			OnMount:       b.Layout.HostMCPTreeMount(id),
		},
	}, nil
}

func (b *Boxes) unregisterMCPFS(ctx context.Context, h *podman.Host, id contract.BoxID) {
	if h == nil || id == "" {
		return
	}
	if err := h.UnregisterMCPFS(ctx, b.Layout, id); err != nil {
		log.Printf("mcpfs unregister %s: %v", id, err)
	}
}
