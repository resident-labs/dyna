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

type hostRegistration struct {
	id       int64
	execOnly bool
}

// readRegistration binds both the route and the immutable role. Even fixed
// host probes must not follow the name to a replacement registration.
func (h *Host) readRegistration(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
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
	if h.registration.Load() == nil {
		h.registration.CompareAndSwap(nil, &hostRegistration{id: a.Registration, execOnly: a.ExecOnly})
	}
	if !h.Registered(a.Registration, a.Destination) || h.registration.Load().execOnly != a.ExecOnly || h.agyHeld.Load() && a.Cutover == "" {
		h.clearProof()
		release()
		return box.AgyAdmission{}, nil, errUnproven
	}
	return a, release, nil
}

func (h *Host) admit(ctx context.Context, id contract.BoxID, mutate bool) (box.AgyAdmission, func(), error) {
	a, release, err := h.readRegistration(ctx, mutate)
	if err != nil {
		return box.AgyAdmission{}, nil, err
	}
	if a.ExecOnly {
		release()
		return box.AgyAdmission{}, nil, box.ErrExecOnly
	}
	if a.Holds(id) {
		release()
		return box.AgyAdmission{}, nil, box.ErrRetained
	}
	return a, release, nil
}

// CommandAdmission checks the current driver and role before a terminal,
// streamed exec or sign-in operation is prepared, even before the cutover.
func (h *Host) CommandAdmission(ctx context.Context, id contract.BoxID) (box.AgyAdmission, error) {
	if h.agyAdmission == nil {
		return box.AgyAdmission{}, errUnproven
	}
	a, release, err := h.admit(ctx, id, false)
	if err != nil {
		return box.AgyAdmission{}, err
	}
	release()
	return a, nil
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

type proofBegin = func(context.Context, box.AgyAdmission) (ProviderProof, func() error, error)

// SetProviderProof supplies the engine's activation-bound witness. A zero
// value means no exception: inspect every process and container normally.
func (h *Host) SetProviderProof(read proofBegin) {
	h.providerProof = read
}

// ProvePlacement must run off the scheduler lock on an already-established
// master. Never create a new connection or restore forwards to answer it.
func (h *Host) ProvePlacement(ctx context.Context, a box.AgyAdmission) error {
	if err := h.lock(ctx); err != nil {
		return err
	}
	defer h.unlock()
	return h.checkPlacement(ctx, a, h.providerProof)
}

// PlacementObservation binds one pass to the exact route used for its scan.
// It owns no link and is neither a durable witness nor authority to run work.
type PlacementObservation struct {
	host                    *Host
	socket                  string
	registration            int64
	generation, uncertainty uint64
}

// Current is only the local part of allocation revalidation. Never acquire
// the driver or registry locks here: the caller can be the store writer.
func (o PlacementObservation) Current() bool {
	h := o.host
	if h == nil || !h.sameMaster(o.socket) {
		return false
	}
	p := h.agyProof.Load()
	return p != nil && p.socket == o.socket && h.Registration() == o.registration &&
		h.Generation() == o.generation && h.uncertainty.Load() == o.uncertainty && !h.forgotten.Load()
}

// ForgetPlacement revokes even an in-flight observation before the registry
// removes this driver. Closing its master can wait until after the unlock.
func (h *Host) ForgetPlacement() { h.forgotten.Store(true) }

// ObservePlacement never queues speculative work behind a busy master. The
// caller captures its pass-local witness in begin, bracketing the same scan.
func (h *Host) ObservePlacement(ctx context.Context, a box.AgyAdmission, begin proofBegin) (PlacementObservation, error) {
	if !a.Engine || a.Cutover == "" || h.forgotten.Load() {
		return PlacementObservation{}, errUnproven
	}
	if err := ctx.Err(); err != nil {
		return PlacementObservation{}, err
	}
	select {
	case h.gate <- struct{}{}:
		defer h.unlock()
	default:
		return PlacementObservation{}, errUnproven
	}
	o := PlacementObservation{host: h, registration: a.Registration, generation: h.Generation(), uncertainty: h.uncertainty.Load()}
	if err := h.checkPlacement(ctx, a, begin); err != nil {
		return PlacementObservation{}, err
	}
	if err := ctx.Err(); err != nil {
		return PlacementObservation{}, err
	}
	if p := h.agyProof.Load(); p != nil {
		o.socket = p.socket
	}
	if !o.Current() {
		return PlacementObservation{}, errUnproven
	}
	return o, nil
}

func (h *Host) checkPlacement(ctx context.Context, a box.AgyAdmission, begin proofBegin) error {
	if h.agyAdmission == nil || !h.restored {
		return errUnproven
	}
	current, release, err := h.admit(ctx, "", false)
	if err != nil {
		return err
	}
	defer release()
	if !a.Equal(current) {
		return errUnproven
	}
	return h.proveAgyWith(ctx, current, begin)
}

// AgyProven projects eligibility for placement. Actual commands recheck
// under the master's gate; this read alone never authorizes a host operation.
func (h *Host) AgyProven(a box.AgyAdmission) bool {
	if r := h.registration.Load(); a.ExecOnly || r != nil && r.execOnly {
		return false
	}
	if a.Cutover == "" {
		return !h.agyHeld.Load() && (a.Registration == 0 || h.Registered(a.Registration, a.Destination))
	}
	// A pinned route is not cached authority for the engine's supervisor.
	if a.Engine {
		return false
	}
	p := h.agyProof.Load()
	if p == nil || !p.admission.Equal(a) {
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
// On engine registrations keep only the socket link, not a reusable proof:
// every caller must bracket a fresh observation with the live owner check.
func (h *Host) proveAgy(ctx context.Context, a box.AgyAdmission) error {
	return h.proveAgyWith(ctx, a, h.providerProof)
}

func (h *Host) proveAgyWith(ctx context.Context, a box.AgyAdmission, begin proofBegin) (err error) {
	if a.ExecOnly {
		return box.ErrExecOnly
	}
	if h.AgyProven(a) {
		return nil
	}
	defer func() {
		if err != nil {
			h.clearProof()
		}
	}()
	ssh, err := h.masterOnly()
	if err != nil {
		return err
	}
	var witness ProviderProof
	var check func() error
	if a.Engine {
		if begin == nil {
			return errUnproven
		}
		witness, check, err = begin(ctx, a)
		if err != nil {
			return err
		}
		if check == nil {
			return errProviderProof
		}
	}
	var socket string
	if old := h.agyProof.Load(); old != nil && h.sameMaster(old.socket) {
		socket = old.socket
		ssh[2] = socket
	} else {
		h.clearProof()
		socket, err = h.pinMaster(ssh)
		if err != nil {
			return err
		}
		defer func() {
			if err != nil {
				_ = os.Remove(socket)
			}
		}()
	}
	// Isolation grants no legacy inventory exception: it pins the registered
	// transport and checks each selected namespace instead of scanning peers.
	if !a.Isolated {
		observed, err := h.inspectAgy(ctx, ssh, a.Cutover, witness)
		if err != nil {
			return err
		}
		expected := slices.DeleteFunc(slices.Clone(a.Retained), func(r box.RetainedNamespace) bool { return r.Digest == "" })
		if !slices.Equal(observed, expected) {
			return errUnproven
		}
	}
	if check != nil {
		if err = check(); err != nil {
			return err
		}
	}
	if !h.sameMaster(socket) {
		return errUnproven
	}
	a.Retained = slices.Clone(a.Retained)
	h.agyProof.Store(&agyProof{admission: a, socket: socket})
	return nil
}

const checkExistingMounts = `if podman container exists "$id"; then check_mounts "$id"; else [[ $? == 1 ]] || exit 33; fi
`

// A successful scan of the real lock directory, not just an absent epoch,
// distinguishes a namespace that has never been acquired from a broken one.
const namespaceAbsent = `namespace_absent() {
 local dir=$root/locks prefix=box-$1 found stamp
 [[ -d $dir && -r $dir && -x $dir && ! -L $dir ]] || return 1
 stamp=$(stat -c '%d:%i:%z' -- "$dir") || return 1
 found=$(find "$dir" -maxdepth 1 \( -name "$prefix" -o -name "$prefix.*" \) -printf x -quit) || return 1
 [[ -z $found && -n $stamp && ! -L $dir ]] || return 1
 local final
 final=$(stat -c '%d:%i:%z' -- "$dir") && [[ $stamp == "$final" ]] || return 1
 printf '%s' "$stamp"
}
`

// The store lease rules out known retentions before taking the lock. Look
// for a returned disk, stale bind or unexpected Compose member under the same
// host lock as the operation, before even advancing the epoch. A timeout
// after cutover never enters the stale-lock recovery path.
const guardedNamespaceScript = "allow_history=0\n" + checkedNamespace
const isolatedNamespaceScript = "allow_history=1\n" + checkedNamespace
const checkedNamespace = namespaceSetup + agyChecks + namespaceAbsent + `
check_namespace() {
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
  check_volume "$name" "$allow_history"
 done <<< "$names"
 [[ $expected == "$tagged" ]] || exit 33
 members=$(podman ps -aq --no-trunc --filter "label=dyna.stack=$id") || exit 33
 if [[ -n $members ]]; then mapfile -t all <<< "$members"; check_mounts "${all[@]}"; fi
` + checkExistingMounts + `}
# A guarded read is itself a real acquisition: close takes its epoch before
# StopBox and RemoveBox, with a mandatory fresh proof between operations.
# Preflight before creating any lock files. A later failed use must leave a
# complete fence, never a lock with no epoch. Only a pristine directory can
# authorize initialization. Never reconstruct a lost generation.
base=$root/locks/box-$id
fresh=0
if [[ ! -e $base.epoch ]]; then
 [[ $id =~ ^box_[A-Za-z0-9]+$ ]] || exit 33
 before=$(namespace_absent "$id") || exit 33
 check_namespace
 after=$(namespace_absent "$id") && [[ $before == "$after" ]] || exit 33
 fresh=1
fi
` + namespaceLock + `
if [[ $fresh == 1 && ! -e $base.epoch ]]; then
 (set -C; printf '1\n' > "$base.epoch") || exit 251
fi
[[ -f $base.epoch && ! -L $base.epoch ]] || exit 251
if [[ $mode != read ]]; then check_namespace; fi
` + namespaceBody
