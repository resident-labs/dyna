package podman

import "context"

// execOnlyProbe handles just the two fixed probes allowed on an exec-only
// host. A full host takes the usual managed route, including a fresh role
// check and any required inventory, even while its engine identity is unknown.
func (h *Host) execOnlyProbe(ctx context.Context, heartbeat bool) ([]byte, bool, error) {
	if h.agyAdmission == nil {
		return nil, false, nil
	}
	if r := h.registration.Load(); r != nil && !r.execOnly {
		return nil, false, nil
	}
	if err := h.lock(ctx); err != nil {
		return nil, false, err
	}
	defer h.unlock()
	a, release, err := h.readRegistration(ctx, false)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if !a.ExecOnly {
		return nil, false, nil
	}
	if err := h.connect(ctx); err != nil {
		return nil, true, err
	}
	pin, out, err := h.execOnlyFrame(ctx, heartbeat)
	if err == nil {
		pin.Release()
	}
	return out, true, err
}

// ObserveExecOnly observes identity, not physical inventory. It never starts
// or restores a connection. Keep the pin until the whole batch is current.
// The caller compares the machine ID privately; never report the value.
func (h *Host) ObserveExecOnly(ctx context.Context, registration int64, destination string) (AgyInspection, string, error) {
	if err := h.lock(ctx); err != nil {
		return AgyInspection{}, "", err
	}
	defer h.unlock()
	if !h.Registered(registration, destination) || !h.masterReset {
		return AgyInspection{}, "", errUnproven
	}
	a, release, err := h.readRegistration(ctx, false)
	if err != nil {
		return AgyInspection{}, "", errUnproven
	}
	defer release()
	if !a.ExecOnly {
		return AgyInspection{}, "", errUnproven
	}
	pin, out, err := h.execOnlyFrame(ctx, false)
	if err != nil {
		return AgyInspection{}, "", err
	}
	id, err := ParseMachineID(out)
	if err != nil {
		pin.Release()
		return AgyInspection{}, "", err
	}
	return pin, id, nil
}

// Call only under the master gate, after a positive role lookup. Never
// accept arbitrary argv, join a previous command or install a compute proof.
func (h *Host) execOnlyFrame(ctx context.Context, heartbeat bool) (AgyInspection, []byte, error) {
	ssh, err := h.masterOnly()
	if err != nil {
		return AgyInspection{}, nil, err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return AgyInspection{}, nil, errUnproven
	}
	pin := AgyInspection{host: h, generation: h.Generation(), socket: socket}
	ctx = context.WithValue(ctx, remoteCancelKey{}, false)
	var out []byte
	if heartbeat {
		out, err = h.executeFrame(ctx, ssh, nil, "bash", "-c", execOnlyScript)
	} else {
		out, err = h.executeFrame(ctx, ssh, nil, "cat", "/etc/machine-id")
	}
	if err != nil || ctx.Err() != nil || !pin.Current(h) {
		pin.Release()
		if ctx.Err() != nil {
			return AgyInspection{}, nil, ctx.Err()
		}
		return AgyInspection{}, nil, errInventoryTransport
	}
	return pin, out, nil
}
