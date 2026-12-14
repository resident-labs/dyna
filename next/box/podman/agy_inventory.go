package podman

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// Only directory identity leaves the lookup. Open each component relative
// to the previous one, never follow a workspace symlink or read a file.
const agyVolumeIdentity = `
sub volume_identity {
 my ($path,$inventory,$report) = @_;
 my $flags = O_RDONLY | O_DIRECTORY | O_NOFOLLOW;
 sysopen(my $volume, $path, $flags) or exit 33;
 sysopen(my $root, "/proc/self/fd/".fileno($volume)."/_data", $flags) or exit 33;
 my @root = stat($root) or exit 33;
 my $identity = "$root[0]:$root[1]";
 my $state;
 unless (sysopen($state, "/proc/self/fd/".fileno($root)."/state", $flags)) {
  exit 33 unless $! == ENOENT;
  return $identity;
 }
 if (my @s = lstat("/proc/self/fd/".fileno($state)."/agy")) {
  exit 33 unless -d _;
  unless ($inventory) {
   print "DYNA-HISTORY\n" if $report;
   exit 35;
  }
  return "$identity:$s[0]:$s[1]:$s[10]";
 }
 exit 33 unless $! == ENOENT;
 return $identity;
}`

// Apply the same metadata checks during inventory and, under the owning
// namespace lock, immediately before starting an existing container.
const agyMountChecks = `check_mounts() {
 local mounts dest source
 mounts=$(podman container inspect --format '{{range .Mounts}}{{println .Destination}}{{printf "S%s\n" .Source}}{{end}}' "$@") || return 33
 while IFS= read -r dest; do
  case "$dest" in
   S/*)
    source=${dest#S}
    case "$source" in /|"$root/agy"|"$root/agy/"*) exit 32;; esac
    [[ "$root/agy" != "$source/"* ]] || exit 32;;
   /|/opt|/opt/agy|/opt/agy/*|/box/state|/box/state/agy|/box/state/agy/*) exit 32;;
  esac
 done <<< "$mounts"
}
`

const agyChecks = agyMountChecks + `check_volume() {
 local name=$1 meta
 meta=$(podman volume inspect --format '{{.Driver}} {{len .Options}} {{.Mountpoint}}' "$name" </dev/null) || exit 33
 [[ $meta == "local 0 $volume_root/$name/_data" ]] || exit 33
 podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -e '` + agyVolumeIdentity + `
 volume_identity(@ARGV);' -- "$volume_root/$name" "${2:-0}" "${report_history:-0}" </dev/null || exit $?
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

// StartContainer checks the actual binds even for old containers started only to archive.
func (h *Host) StartContainer(ctx context.Context, id contract.BoxID) error {
	return h.startContainer(ctx, id, false)
}

// StartRetiredContainer also rules out historical workspace state after cutover.
func (h *Host) StartRetiredContainer(ctx context.Context, id contract.BoxID) error {
	return h.startContainer(ctx, id, true)
}

func (h *Host) startContainer(ctx context.Context, id contract.BoxID, retired bool) error {
	guard := agyChecks + "root=" + quote(h.dataDir) + "\n" + `check_mounts "$id" || {
 # An orphan may already be uninspectable. Keep the same narrow recovery
 # as a failed start and leave the launch failed for reconciliation.
 recover_removing "$id" || true
 exit 33
}
`
	if retired {
		guard += `volume_root=$(podman info --format '{{.Store.VolumePath}}') || exit 33
[[ $volume_root == /* && -d $volume_root && ! -L $volume_root ]] || exit 33
check_volume "dyna-box-$id"
`
	}
	err := h.guardedStart(ctx, id, guard)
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
		return nil, inventoryFailure{"master", "registered host has no matching live SSH master"}
	}
	return h.masterOnly()
}

// During initial forward restoration the master exists but h.restored is not
// set yet. Its verification must also refuse fallback or an uncertain command.
func (h *Host) masterOnly() ([]string, error) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if len(h.pendingCancels) != 0 {
		return nil, inventoryFailure{"master", "a previous host operation is unconfirmed"}
	}
	return append(h.base(), "-o", "ProxyCommand=false"), nil
}
