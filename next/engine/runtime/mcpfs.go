package runtime

import (
	"context"
	"errors"
	"log"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
)

// mcpfsReady ensures dyna-mcpfs.service is mounted on a compute host and registers id's isolated
// scope and socket before the container binds /box/mcp and /run/dyna/mcpfs.
// On an engine host that lacks FUSE (for example local tests or an unconfigured engine host),
// it logs once and returns ready=false so existing boxes still start without /box/mcp.
func (b *Boxes) mcpfsReady(ctx context.Context, name contract.HostName, id contract.BoxID) (bool, error) {
	h, err := b.host(ctx, name)
	if err != nil {
		return false, err
	}
	if err := b.installHost(ctx, name); err != nil {
		return false, err
	}
	if err := h.EnsureMCPFS(ctx, b.Layout); err != nil {
		var down box.ShareDown
		if errors.As(err, &down) {
			if engineHost, eerr := b.onEngineHost(ctx, name); eerr == nil && engineHost {
				log.Printf("host %s: mcpfs unavailable (%s); starting %s without /box/mcp", name, down.Reason, id)
				return false, nil
			}
			down.Host = string(name)
			return false, down
		}
		return false, err
	}
	if err := h.RegisterMCPFS(ctx, b.Layout, id); err != nil {
		return false, err
	}
	return true, nil
}

// mcpfsMounts prepares the host's dyna-mcpfs.service for id and returns the two read-only mounts
// bound exclusively into id's container: its isolated socket dir (/run/dyna/mcpfs) and its scoped tree (/box/mcp).
func (b *Boxes) mcpfsMounts(ctx context.Context, name contract.HostName, id contract.BoxID) ([]box.Mount, error) {
	ready, err := b.mcpfsReady(ctx, name, id)
	if err != nil || !ready {
		return nil, err
	}
	return []box.Mount{
		{HostPath: b.Layout.HostMCPSocketFolder(id), BoxPath: "/run/dyna/mcpfs", ReadOnly: true},
		{HostPath: b.Layout.HostMCPBoxMount(id), BoxPath: "/box/mcp", ReadOnly: true, OnMount: b.Layout.HostMCPMount()},
	}, nil
}

func (b *Boxes) unregisterMCPFS(ctx context.Context, h *podman.Host, id contract.BoxID) {
	if h == nil || id == "" {
		return
	}
	_ = h.UnregisterMCPFS(ctx, b.Layout, id)
}
