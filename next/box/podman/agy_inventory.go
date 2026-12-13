package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/contract"
)

// The account and volume contents never cross the host boundary. Namespace
// epochs outlive volume removal and predate agy: a new machine reusing an
// old host name cannot vouch for a box whose epoch it doesn't have.
//
// Do not use namespaceScript here: even its read mode creates lock files and
// can recover a stale lock. Take the existing locks shared, with no recovery.
const agyInventoryScript = `set -euo pipefail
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
 mounts=$(podman container inspect --format '{{range .Mounts}}{{println .Destination}}{{println .Source}}{{end}}' "${all[@]}")
 while IFS= read -r dest; do
  case "$dest" in "$root/agy"|"$root/agy/"*|/opt/agy|/opt/agy/*|/box/state/agy|/box/state/agy/*) exit 32;; esac
 done <<< "$mounts"
fi
if pgrep -f '^/opt/agy/antigravity([[:space:]]|$)' >/dev/null; then exit 32; else [[ $? == 1 ]] || exit 33; fi
volume_root=$(podman info --format '{{.Store.VolumePath}}')
[[ $volume_root == /* && -d $volume_root && ! -L $volume_root ]] || exit 33
disk=$(find "$volume_root" -mindepth 1 -maxdepth 1 -name 'dyna-box-*' -printf '%f\n' | sort)
[[ $names == "$disk" ]] || exit 33
while IFS= read -r name; do
 [[ -n $name ]] || continue
 id=${name#dyna-box-}
 [[ $id =~ ^box_[A-Za-z0-9]+$ ]] || exit 33
 base=$root/locks/box-$id
 for path in "$base.lock" "$base.rotate" "$base.epoch"; do [[ -f $path && ! -L $path ]] || exit 34; done
 exec 8< "$base.lock" 9< "$base.rotate"
 flock -sn 8 && flock -sn 9 && [[ /proc/$$/fd/8 -ef $base.lock ]] || exit 34
 IFS= read -r value < "$base.epoch" || exit 34
 [[ $value =~ ^[1-9][0-9]*$ ]] || exit 34
 meta=$(podman volume inspect --format '{{.Driver}} {{len .Options}} {{.Mountpoint}}' "$name" </dev/null)
 dir=$volume_root/$name/_data
 [[ $meta == "local 0 $dir" && ! -L $volume_root/$name ]] || exit 33
 # Anchor both lookups on an open directory, never traverse a workspace
 # symlink, and distinguish ENOENT from a failed lookup. Read no files.
 podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -e '
  sysopen(my $root, $ARGV[0], O_RDONLY | O_DIRECTORY | O_NOFOLLOW) or exit 33;
  sysopen(my $state, "/proc/self/fd/".fileno($root)."/state", O_RDONLY | O_DIRECTORY | O_NOFOLLOW) or exit($! == ENOENT ? 0 : 33);
  exit 35 if lstat("/proc/self/fd/".fileno($state)."/agy");
  exit($! == ENOENT ? 0 : 33);' -- "$dir" </dev/null
 printf 'volume %s %s\n' "$id" "$value"
 exec 9<&- 8<&-
done <<< "$names"
end_ids=$(containers)
end_names=$(volumes)
[[ $ids == "$end_ids" && $names == "$end_names" ]] || exit 36
printf 'complete %s\n' "$2"`

// VerifyAgyRetired inspects every local box volume and container, including
// stopped and orphaned ones. Only a complete framed response is evidence.
func (h *Host) VerifyAgyRetired(ctx context.Context, cutover string, history []contract.BoxID) (string, error) {
	var input bytes.Buffer
	for _, id := range history {
		fmt.Fprintln(&input, id)
	}
	select {
	case h.shortGate <- struct{}{}:
		defer func() { <-h.shortGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	out, err := h.executeOver(ctx, h.direct(), input.Bytes(), "bash", "-c", agyInventoryScript, "dyna-agy-inventory", h.dataDir, cutover)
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
