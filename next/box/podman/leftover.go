package podman

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// LeftoverState only decides whether to attempt normal fenced cleanup. No
// observation of runnable resources authorizes a purge or retires a debt.
type LeftoverState uint8

const (
	LeftoverRecovering LeftoverState = iota
	LeftoverNeedsCleanup
	LeftoverIdle
)

// PrepareLeftover never connects or restores forwards. HostReady can outlive
// the master, and identification can invalidate the initial route proof.
func (h *Host) PrepareLeftover(ctx context.Context, id contract.BoxID, slice string, observe bool) (LeftoverState, error) {
	if err := h.lock(ctx); err != nil {
		return 0, err
	}
	defer h.unlock()
	a, release, err := h.admit(ctx, id, false)
	if err != nil {
		return 0, err
	}
	defer release()
	if a.Cutover == "" {
		return LeftoverNeedsCleanup, nil
	}
	if !h.restored {
		return LeftoverRecovering, nil
	}
	if err := h.proveAgy(ctx, a); err != nil {
		return 0, err
	}
	if !a.Isolated || !observe {
		return LeftoverNeedsCleanup, nil
	}
	// A read-only observation must not even retry an older cancellation.
	uncertainty := h.uncertainty.Load()
	if _, err := h.masterOnly(); err != nil {
		return 0, err
	}
	ssh := h.provenSSH()
	ctx, cancel := context.WithTimeout(ctx, heartbeatProbe)
	defer cancel()
	sockets := filepath.Dir((box.Layout{HostData: h.dataDir}).HostSocketFolder(id))
	out, err := h.executeFrame(ctx, ssh, nil, "bash", "-c", idleLeftoverScript, "dyna-idle-leftover", h.dataDir, string(id), slice, sockets)
	if err != nil {
		return 0, NamespaceUncertain{Box: id, Err: err}
	}
	if h.uncertainty.Load() != uncertainty || !h.sameMaster(ssh[2]) || !h.Registered(a.Registration, a.Destination) {
		return 0, NamespaceUncertain{Box: id, Err: errUnproven}
	}
	switch string(out) {
	case "normal\n":
		return LeftoverNeedsCleanup, nil
	case "idle\n":
		return LeftoverIdle, nil
	default:
		return 0, NamespaceUncertain{Box: id, Err: errors.New("invalid leftover observation")}
	}
}

// Before cutover, reading an epoch and removing containers could leave the
// lock, rotation lock and birth record without ever writing an epoch. Never
// distinguish that history from a lost epoch by inventing a generation.
// Instead pin both existing locks read-only and prove there is nothing to
// stop. A partial fence or a live resource still requires intervention.
const idleLeftoverScript = `set -euo pipefail
export LC_ALL=C
root=$1 id=$2 slice=$3 sockets=$4
[[ $id =~ ^box_[A-Za-z0-9]+$ && ( -z $slice || $slice == "dyna-$id.slice" ) ]] || exit 33
dir=$root/locks
base=$dir/box-$id
if [[ -e $base.epoch || ! -e $base.lock ]]; then echo normal; exit 0; fi
stable() {
 [[ -d $dir && -r $dir && -x $dir && ! -L $dir ]] || exit 33
 local files=("$base".*)
 [[ ${#files[@]} == 3 && ! -e $base && ! -L $base ]] || exit 33
 for file in "$base.lock" "$base.rotate" "$base.born"; do
  [[ -f $file && ! -L $file ]] || exit 33
 done
}
stable
exec 8<"$base.lock" 9<"$base.rotate"
flock -sn 8 && flock -sn 9 || exit 252
[[ /proc/$$/fd/8 -ef $base.lock && /proc/$$/fd/9 -ef $base.rotate ]] || exit 33
# Only this shell may hold the locks. A metadata command can outlive it.
(
exec 8<&- 9<&-
if podman container exists "$id"; then exit 33; else [[ $? == 1 ]] || exit 33; fi
if podman pod exists "dyna-pod-$id"; then exit 33; else [[ $? == 1 ]] || exit 33; fi
for label in dyna.stack dyna.box; do
 members=$(podman ps -aq --no-trunc --filter "label=$label=$id") || exit 33
 [[ -z $members ]] || exit 33
done
[[ -d $sockets && ! -L $sockets && -x $sockets ]] || exit 33
socket=$(find "$sockets" -maxdepth 1 -name "$id" -printf x -quit) || exit 33
[[ -z $socket ]] || exit 33
state=$(systemctl --user show "dyna-$id.slice" --all -p ActiveState,SubState,Job,ControlGroup | sort) || exit 33
[[ $state == $'ActiveState=inactive\nControlGroup=\nJob=\nSubState=dead' ]] || exit 33
)
stable
[[ /proc/$$/fd/8 -ef $base.lock && /proc/$$/fd/9 -ef $base.rotate ]] || exit 33
echo idle
`
