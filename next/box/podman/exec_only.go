package podman

import (
	"context"
	"errors"
	"os"
)

var errExecOnlyTransport = errors.New("exec-only probe transport failed")

// execOnlyProbe handles just the two fixed probes allowed on an exec-only
// host. A full host takes the usual managed route.
func (h *Host) execOnlyProbe(ctx context.Context, heartbeat bool) ([]byte, bool, error) {
	if h.hostAdmission == nil {
		return nil, false, nil
	}
	if r := h.registration.Load(); r != nil && !r.execOnly {
		return nil, false, nil
	}
	if err := h.lock(ctx); err != nil {
		return nil, false, err
	}
	defer h.unlock()
	a, err := h.readRegistration(ctx)
	if err != nil {
		return nil, false, err
	}
	if !a.ExecOnly {
		return nil, false, nil
	}
	if err := h.connect(ctx); err != nil {
		return nil, true, err
	}
	out, err := h.execOnlyFrame(ctx, heartbeat)
	return out, true, err
}

// Call only under the master gate, after a positive role lookup. Never
// accept arbitrary argv or join a previous command.
func (h *Host) execOnlyFrame(ctx context.Context, heartbeat bool) ([]byte, error) {
	ssh, err := h.masterOnly()
	if err != nil {
		return nil, err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return nil, errUnproven
	}
	defer os.Remove(socket)
	generation := h.Generation()
	ctx = context.WithValue(ctx, remoteCancelKey{}, false)
	var out []byte
	if heartbeat {
		out, err = h.executeFrame(ctx, ssh, nil, "bash", "-c", execOnlyScript)
	} else {
		out, err = h.executeFrame(ctx, ssh, nil, "cat", "/etc/machine-id")
	}
	if err != nil || ctx.Err() != nil || h.Generation() != generation || !h.sameMaster(socket) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errExecOnlyTransport
	}
	return out, nil
}
