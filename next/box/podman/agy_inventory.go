package podman

import (
	"context"
	"errors"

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

// RequireAgyRetired checks a late or reconnected host before admitting local work under the cutover. A previous
// registration under the same name is not evidence: the proof covers only the current driver, registration and master.
func (h *Host) RequireAgyRetired(ctx context.Context, cutover string) error {
	if err := h.lock(ctx); err != nil {
		return err
	}
	defer h.unlock()
	if h.agyAdmission == nil {
		return errUnproven
	}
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
		h.clearProof()
		return errors.New("box start refused: legacy agy mounts or state could not be ruled out")
	}
	return err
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
