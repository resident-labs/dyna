package podman

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

var errUnproven = errors.New("host registration changed")

// SetHostAdmission installs the registered host's store check before its first
// heartbeat.
func (h *Host) SetHostAdmission(read func(context.Context) (box.HostAdmission, error)) {
	h.hostAdmission = read
}

type hostRegistration struct {
	id       int64
	execOnly bool
}

// readRegistration binds both the route and the immutable role. Even fixed
// host probes must not follow the name to a replacement registration.
func (h *Host) readRegistration(ctx context.Context) (box.HostAdmission, error) {
	if h.hostAdmission == nil {
		return box.HostAdmission{}, nil
	}
	a, err := h.hostAdmission(ctx)
	if err != nil {
		return box.HostAdmission{}, err
	}
	if h.registration.Load() == nil {
		h.registration.CompareAndSwap(nil, &hostRegistration{id: a.Registration, execOnly: a.ExecOnly})
	}
	if !h.Registered(a.Registration, a.Destination) || h.registration.Load().execOnly != a.ExecOnly {
		h.stopShareRoute()
		return box.HostAdmission{}, errUnproven
	}
	return a, nil
}

func (h *Host) admit(ctx context.Context, id contract.BoxID) (box.HostAdmission, error) {
	a, err := h.readRegistration(ctx)
	if err != nil {
		return box.HostAdmission{}, err
	}
	if a.ExecOnly {
		return box.HostAdmission{}, box.ErrExecOnly
	}
	if a.Holds(id) {
		return box.HostAdmission{}, box.ErrRetained
	}
	return a, nil
}

// CommandAdmission checks the current driver and role before a terminal,
// streamed exec or sign-in operation is prepared.
func (h *Host) CommandAdmission(ctx context.Context, id contract.BoxID) (box.HostAdmission, error) {
	if h.hostAdmission == nil {
		return box.HostAdmission{}, errUnproven
	}
	return h.admit(ctx, id)
}

// Registration is the immutable ledger row bound by this driver's first
// managed operation. It is zero before admission.
func (h *Host) Registration() int64 {
	if r := h.registration.Load(); r != nil {
		return r.id
	}
	return 0
}

// Registered binds a cached driver to the ledger row it first admitted. Even a
// matching SSH destination cannot carry a receipt across removal and re-add.
func (h *Host) Registered(registration int64, destination string) bool {
	return registration > 0 && registration == h.Registration() && destination == h.destination && !h.forgotten.Load()
}

// Forget marks a driver retired before the registry removes it.
func (h *Host) Forget() {
	h.forgotten.Store(true)
	h.stopShareRoute()
}

func (h *Host) sameMaster(socket string) bool {
	primary, err := os.Lstat(h.socket)
	if err != nil {
		return false
	}
	pinned, err := os.Lstat(socket)
	return err == nil && pinned.Mode()&os.ModeSymlink == 0 && os.SameFile(primary, pinned)
}

// Pin an exec-only probe or a retaining stop to one control socket inode.
// SSH's fallback must already have been disabled by masterOnly.
func (h *Host) pinMaster(ssh []string) (string, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	socket := filepath.Join(filepath.Dir(h.socket), hex.EncodeToString(nonce[:]))
	if err := os.Link(h.socket, socket); err != nil {
		return "", errUnproven
	}
	if !h.sameMaster(socket) {
		_ = os.Remove(socket)
		return "", errUnproven
	}
	ssh[2] = socket
	return socket, nil
}

// masterOnly returns an SSH command that uses only an existing control master
// and refuses to open a new connection or fall back.
func (h *Host) masterOnly() ([]string, error) {
	if h.forgotten.Load() {
		return nil, errUnproven
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if len(h.pendingCancels) != 0 {
		return nil, errors.New("a previous host operation is unconfirmed")
	}
	return append(h.base(), "-o", "ProxyCommand=false"), nil
}

// registeredMaster returns a master-only SSH command after verifying that the
// current driver still owns destination and has an established master.
func (h *Host) registeredMaster(destination string) ([]string, error) {
	if h.destination != destination || !h.restored {
		return nil, errors.New("registered host has no matching live SSH master")
	}
	return h.masterOnly()
}
