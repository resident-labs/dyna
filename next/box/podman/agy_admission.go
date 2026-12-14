package podman

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

var errUnproven = errors.New("host quarantined pending proof of the registered compute namespace")

// SetAgyAdmission installs the registered host's store fence before its first
// heartbeat. The release pins the store decision, never a SQL transaction.
func (h *Host) SetAgyAdmission(read func(context.Context, bool) (box.AgyAdmission, func(), error)) {
	h.agyAdmission = read
}

func (h *Host) admit(ctx context.Context, id contract.BoxID, mutate bool) (box.AgyAdmission, func(), error) {
	if h.agyAdmission == nil {
		return box.AgyAdmission{}, func() {}, nil
	}
	a, release, err := h.agyAdmission(ctx, mutate)
	if err != nil {
		return box.AgyAdmission{}, nil, err
	}
	if a.Cutover != "" {
		h.agyHeld.Store(true)
	}
	h.registration.CompareAndSwap(0, a.Registration)
	if !h.Registered(a.Registration, a.Destination) || h.agyHeld.Load() && a.Cutover == "" {
		h.clearProof()
		release()
		return box.AgyAdmission{}, nil, errUnproven
	}
	if a.Holds(id) {
		release()
		return box.AgyAdmission{}, nil, box.ErrRetained
	}
	return a, release, nil
}

// Keep the proof bound to a single socket inode. A delayed exec or SSH
// command must never follow the usual control path to a replacement master.
type agyProof struct {
	admission box.AgyAdmission
	socket    string
}

func (h *Host) clearProof() {
	if old := h.agyProof.Swap(nil); old != nil {
		_ = os.Remove(old.socket)
	}
}

func (h *Host) provenSSH() []string {
	ssh := append(h.base(), "-o", "ProxyCommand=false")
	ssh[2] = "none"
	if p := h.agyProof.Load(); p != nil {
		ssh[2] = p.socket
	}
	return ssh
}

// Registered binds a cached driver to the ledger row it first admitted. Even a
// matching SSH destination cannot carry a receipt across removal and re-add.
func (h *Host) Registered(registration int64, destination string) bool {
	return registration > 0 && registration == h.registration.Load() && destination == h.destination
}

// AgyProven projects eligibility for placement. Actual commands recheck
// under the master's gate; this read alone never authorizes a host operation.
func (h *Host) AgyProven(a box.AgyAdmission) bool {
	if a.Cutover == "" {
		return !h.agyHeld.Load() && (a.Registration == 0 || h.Registered(a.Registration, a.Destination))
	}
	p := h.agyProof.Load()
	if p == nil || p.admission.Registration != a.Registration || p.admission.Destination != a.Destination || p.admission.Cutover != a.Cutover || !slices.Equal(p.admission.Retained, a.Retained) {
		return false
	}
	return h.sameMaster(p.socket)
}

func (h *Host) sameMaster(socket string) bool {
	primary, err := os.Lstat(h.socket)
	if err != nil {
		return false
	}
	pinned, err := os.Lstat(socket)
	return err == nil && pinned.Mode()&os.ModeSymlink == 0 && os.SameFile(primary, pinned)
}

// Pin both the inventory and a pre-cutover retaining stop to one control
// socket inode. SSH's fallback must already have been disabled by masterOnly.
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

// Called under the master gate, before replaying even the first forward.
func (h *Host) proveAgy(ctx context.Context, a box.AgyAdmission) error {
	if h.AgyProven(a) {
		return nil
	}
	h.clearProof()
	ssh, err := h.masterOnly()
	if err != nil {
		return err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return err
	}
	observed, err := h.inspectAgy(ctx, ssh, a.Cutover)
	if err != nil {
		_ = os.Remove(socket)
		return err
	}
	expected := slices.DeleteFunc(slices.Clone(a.Retained), func(r box.RetainedNamespace) bool { return r.Digest == "" })
	if !slices.Equal(observed, expected) || !h.sameMaster(socket) {
		_ = os.Remove(socket)
		return errUnproven
	}
	a.Retained = slices.Clone(a.Retained)
	h.agyProof.Store(&agyProof{admission: a, socket: socket})
	return nil
}

// The store lease rules out known retentions before taking the lock. Look
// for a returned disk, stale bind or unexpected Compose member under the same
// host lock as the operation, before even advancing the epoch. A timeout
// after cutover never enters the stale-lock recovery path.
const guardedNamespaceScript = namespaceAcquire + agyChecks + `
if [[ $mode != read ]]; then
 set -o pipefail
 [[ $id =~ ^box_[A-Za-z0-9]+$ ]] || exit 33
 volume_root=$(podman info --format '{{.Store.VolumePath}}') || exit 33
 [[ $volume_root == /* && $(realpath -e -- "$volume_root") == "$volume_root" ]] || exit 33
 names=$(podman volume ls --format '{{.Name}}' --filter "name=^dyna-box-$id(-|$)" | sort) || exit 33
 disk=$(find "$volume_root" -mindepth 1 -maxdepth 1 \( -name "dyna-box-$id" -o -name "dyna-box-$id-*" \) -printf '%f\n' | sort) || exit 33
 [[ $names == "$disk" ]] || exit 33
 tagged=$(podman volume ls --format '{{.Name}}' --filter "label=dyna.stack=$id" | sort) || exit 33
 expected=
 while IFS= read -r name; do
  [[ -n $name ]] || continue
  if [[ $name != "dyna-box-$id" ]]; then
   [[ $name =~ ^dyna-box-$id-[a-z0-9][a-z0-9_-]{0,63}$ ]] || exit 33
   expected+="${expected:+$'\n'}$name"
  fi
  check_volume "$name"
 done <<< "$names"
 [[ $expected == "$tagged" ]] || exit 33
 members=$(podman ps -aq --no-trunc --filter "label=dyna.stack=$id") || exit 33
 if [[ -n $members ]]; then mapfile -t all <<< "$members"; check_mounts "${all[@]}"; fi
 if podman container exists "$id"; then check_mounts "$id"; else [[ $? == 1 ]] || exit 33; fi
fi
` + namespaceBody
