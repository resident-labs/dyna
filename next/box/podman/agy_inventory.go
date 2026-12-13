package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Apply the same metadata checks during inventory and, under the owning
// namespace lock, immediately before starting an existing container.
const agyChecks = `check_mounts() {
 local mounts dest
 mounts=$(podman container inspect --format '{{range .Mounts}}{{println .Destination}}{{println .Source}}{{end}}' "$@") || exit 33
 while IFS= read -r dest; do
  case "$dest" in "$root/agy"|"$root/agy/"*|/opt/agy|/opt/agy/*|/box/state/agy|/box/state/agy/*) exit 32;; esac
 done <<< "$mounts"
}
check_volume() {
 local name=$1 meta dir detail=${2:-0}
 meta=$(podman volume inspect --format '{{.Driver}} {{len .Options}} {{.Mountpoint}}' "$name" </dev/null) || exit 33
 dir=$volume_root/$name/_data
 [[ $meta == "local 0 $dir" && ! -L $volume_root/$name ]] || exit 33
 # Anchor both lookups on an open directory, never traverse a workspace
 # symlink, and distinguish ENOENT from a failed lookup. Read no files.
 podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -e '
  sysopen(my $root, $ARGV[0], O_RDONLY | O_DIRECTORY | O_NOFOLLOW) or exit 33;
  if ($ARGV[1]) { my @s = stat($root) or exit 33; print "$s[0]:$s[1]"; }
  sysopen(my $state, "/proc/self/fd/".fileno($root)."/state", O_RDONLY | O_DIRECTORY | O_NOFOLLOW) or exit($! == ENOENT ? 0 : 33);
  if (my @s = lstat("/proc/self/fd/".fileno($state)."/agy")) {
   exit 35 unless $ARGV[1];
   exit 33 unless -d _;
   print ":$s[0]:$s[1]:$s[10]";
   exit 0;
  }
  exit($! == ENOENT ? 0 : 33);' -- "$dir" "$detail" </dev/null || exit $?
}
`

// The account and volume contents never cross the host boundary. Namespace
// epochs outlive volume removal and predate agy: a new machine reusing an
// old host name cannot vouch for a box whose epoch it doesn't have.
//
// Do not use namespaceScript here: even its read mode creates lock files and
// can recover a stale lock. Take the existing locks shared, with no recovery.
const agyInventoryScript = agyChecks + `set -euo pipefail
export LC_ALL=C
root=$1
while IFS= read -r id; do
 [[ $id =~ ^box_[A-Za-z0-9]+$ ]] || exit 31
 epoch=$root/locks/box-$id.epoch
 [[ -f $epoch && ! -L $epoch ]] || exit 31
 IFS= read -r value < "$epoch" || exit 31
 [[ $value =~ ^[1-9][0-9]*$ ]] || exit 31
 printf 'history %s %s\n' "$id" "$value"
done
containers() { podman ps -aq --no-trunc | sort; }
volumes() { podman volume ls --format '{{.Name}}' --filter 'name=^dyna-box-' | sort; }
ids=$(containers)
names=$(volumes)
if [[ -n $ids ]]; then
 mapfile -t all <<< "$ids"
 check_mounts "${all[@]}"
fi
if pgrep -f '^/opt/agy/antigravity([[:space:]]|$)' >/dev/null; then exit 32; else [[ $? == 1 ]] || exit 33; fi
volume_root=$(podman info --format '{{.Store.VolumePath}}')
[[ $volume_root == /* && -d $volume_root && ! -L $volume_root ]] || exit 33
disk=$(find "$volume_root" -mindepth 1 -maxdepth 1 -name 'dyna-box-*' -printf '%f\n' | sort)
[[ $names == "$disk" ]] || exit 33
while IFS= read -r name; do
 [[ -n $name ]] || continue
 # Compose volumes use the owning box's namespace. A suffix alone is
 # not ownership: require the label stackCommands put on the volume.
 [[ $name =~ ^dyna-box-(box_[A-Za-z0-9]+)(-[a-z0-9][a-z0-9_-]{0,63})?$ ]] || exit 33
 id=${BASH_REMATCH[1]}
 if [[ -n ${BASH_REMATCH[2]} ]]; then
  owner=$(podman volume inspect --format '{{index .Labels "dyna.stack"}}' "$name" </dev/null) || exit 33
  [[ $owner == "$id" ]] || exit 33
 fi
 base=$root/locks/box-$id
 for path in "$base.lock" "$base.rotate" "$base.epoch"; do [[ -f $path && ! -L $path ]] || exit 34; done
 exec 8< "$base.lock" 9< "$base.rotate"
 flock -sn 8 && flock -sn 9 && [[ /proc/$$/fd/8 -ef $base.lock ]] || exit 34
 IFS= read -r value < "$base.epoch" || exit 34
 [[ $value =~ ^[1-9][0-9]*$ ]] || exit 34
 check_volume "$name"
 printf 'volume %s %s\n' "${name#dyna-box-}" "$value"
 exec 9<&- 8<&-
done <<< "$names"
end_ids=$(containers)
end_names=$(volumes)
[[ $ids == "$end_ids" && $names == "$end_names" ]] || exit 36
printf 'complete %s\n' "$2"`

// SetBoxCutover supplies the store fence used when restoring box forwards.
func (h *Host) SetBoxCutover(read func(context.Context) (string, func(), error)) { h.boxCutover = read }

// RequireAgyRetired checks a late or reconnected host before admitting local
// work. A previous registration under the same name is not evidence. This
// proof covers only the current driver and master, never global history.
func (h *Host) RequireAgyRetired(ctx context.Context, cutover string) error {
	if err := h.lock(ctx); err != nil {
		return err
	}
	defer h.unlock()
	if h.agyAdmission != nil {
		a, release, err := h.admit(ctx, "", false)
		if err != nil {
			return err
		}
		defer release()
		if a.Cutover != cutover {
			return errUnproven
		}
		return h.proveAgy(ctx, a)
	}
	return h.requireAgyRetired(ctx, cutover)
}

func (h *Host) requireAgyRetired(ctx context.Context, cutover string) error {
	if proof := h.agyRetired.Load(); cutover == "" || proof != nil && *proof == cutover {
		return nil
	}
	ssh, err := h.masterOnly()
	if err != nil {
		return err
	}
	_, err = h.verifyAgyRetired(ctx, ssh, cutover, nil)
	if err == nil {
		h.agyRetired.Store(&cutover)
	}
	return err
}

// StartRetiredContainer refuses to reactivate a pre-cutover bind or a
// workspace with a legacy token, even when starting only to archive it.
func (h *Host) StartRetiredContainer(ctx context.Context, id contract.BoxID) error {
	guard := agyChecks + "root=" + quote(h.dataDir) + "\n" + `check_mounts "$id"
volume_root=$(podman info --format '{{.Store.VolumePath}}') || exit 33
[[ $volume_root == /* && -d $volume_root && ! -L $volume_root ]] || exit 33
check_volume "dyna-box-$id"
`
	err := h.startContainer(ctx, id, guard)
	var exit remoteExit
	if errors.As(err, &exit) && (exit == 32 || exit == 33 || exit == 35) {
		h.agyRetired.Store(nil)
		h.clearProof()
		return errors.New("box start refused: legacy agy mounts or state could not be ruled out")
	}
	return err
}

// VerifyAgyRetired inspects every local box volume and container, including
// stopped and orphaned ones. A preflight or global proof must use the
// registered destination's existing master and never populate the launch cache.
func (h *Host) VerifyAgyRetired(ctx context.Context, destination, cutover string, history []contract.BoxID) (string, error) {
	if err := h.lock(ctx); err != nil {
		return "", err
	}
	defer h.unlock()
	ssh, err := h.registeredMaster(destination)
	if err != nil {
		return "", err
	}
	return h.verifyAgyRetired(ctx, ssh, cutover, history)
}

// Callers hold h.lock through the last command on this connection. They never
// open a new connection, replay forwards or recover a previous operation.
func (h *Host) registeredMaster(destination string) ([]string, error) {
	if h.destination != destination || !h.restored {
		return nil, errors.New("registered host has no matching live SSH master")
	}
	return h.masterOnly()
}

// During initial forward restoration the master exists but h.restored is not
// set yet. Its verification must also refuse fallback or an uncertain command.
func (h *Host) masterOnly() ([]string, error) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if len(h.pendingCancels) != 0 {
		return nil, errors.New("a previous host operation is unconfirmed")
	}
	return append(h.base(), "-o", "ProxyCommand=false"), nil
}

func (h *Host) verifyAgyRetired(ctx context.Context, ssh []string, cutover string, history []contract.BoxID) (string, error) {
	h.agyRetired.Store(nil)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var input bytes.Buffer
	for _, id := range history {
		fmt.Fprintln(&input, id)
	}
	ctx = context.WithValue(ctx, remoteCancelKey{}, false)
	out, err := h.executeFrame(ctx, ssh, input.Bytes(), "bash", "-c", agyInventoryScript, "dyna-agy-inventory", h.dataDir, cutover)
	var exit remoteExit
	if errors.As(err, &exit) {
		switch exit {
		case 31:
			return "", errors.New("missing historical box epoch")
		case 32:
			return "", errors.New("legacy agy mount or process remains")
		case 34:
			return "", errors.New("box namespace is busy or unverified")
		case 35:
			return "", errors.New("legacy agy state remains on a box volume")
		case 36:
			return "", errors.New("container or volume inventory changed during verification")
		}
	}
	if err != nil || bytes.Count(out, []byte("history ")) != len(history) || !bytes.HasSuffix(out, []byte("complete "+cutover+"\n")) {
		return "", errors.New("could not verify the complete host inventory")
	}
	return fmt.Sprintf("%d historical boxes, %d volumes, inventory %x", len(history), bytes.Count(out, []byte("volume ")), sha256.Sum256(out)), nil
}
