package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// Keep the exact bytes digested for Dyna generations. For other containers
// mark any Dyna label, without exporting its name or value.
const agyContainerFormat = `{"ID":{{json .ID}},"Name":{{json .Name}},"Box":{{json (index .Config.Labels "dyna.box")}},"Stack":{{json (index .Config.Labels "dyna.stack")}},{{if not (or (index .Config.Labels "dyna.box") (index .Config.Labels "dyna.stack"))}}"Dyna":"{{range $k,$v := .Config.Labels}}{{if eq (printf "%.5s" $k) "dyna."}}1{{end}}{{end}}",{{end}}"Pod":{{json .Pod}},"Infra":{{json .IsInfra}},"Status":{{json .State.Status}},"PID":{{.State.Pid}},"Restart":{{json .HostConfig.RestartPolicy.Name}},"Mounts":[{{range $i,$m := .Mounts}}{{if $i}},{{end}}{"Type":{{json .Type}},"Source":{{json .Source}},"Destination":{{json .Destination}},"Name":{{json .Name}},"RW":{{.RW}}}{{end}}]}`

// Only ownership and mount metadata leave the host. In particular never send
// an entire inspect object (environment, arguments, mount options and labels).
// Keep every existing namespace locked through both container observations;
// never create a lock, rotate one or recover a previous command for a proof.
const agyRetainedScript = `set -euo pipefail
# The frame appends stderr on failure. Keep command diagnostics off it.
exec 2>/dev/null
export LC_ALL=C
# GNU timeout returns 124 even when its TERM trap runs. Report only the
# interrupted phase. A KILL or a lost frame can leave no marker at all.
phase=50
timed_out() { printf "\000DYNA-AGY:%s\000" "$phase"; exit 124; }
trap timed_out TERM
root=$1
[[ $root == /* && -d $root ]] || exit 40
type -P podman >/dev/null || exit 41
type -P realpath >/dev/null || exit 31
[[ $(realpath -e -- "$root") == "$root" ]] || exit 40
for tool in pgrep perl flock find sort; do type -P "$tool" >/dev/null || exit 31; done
containers() { podman ps -aq --no-trunc | sort; }
volumes() { podman volume ls --format '{{.Name}}' --filter 'name=^dyna-box-' | sort; }
no_process() {
 if pgrep -f '^/opt/agy/antigravity([[:space:]]|$)' >/dev/null; then exit 32; else [[ $? == 1 ]] || exit 39; fi
}
# Only the opaque launch fingerprint and immutable ID cross to the host.
# The expected observation stays with the engine. Bracket the inventory
# with process and isolation samples; an absent/duplicate subject is loss.
phase=51
mount=$3
approval=${4:-}
binary=${5:-}
share_socket=${6:-}
share_cache=${7:-}
provider=${8:-}
if [[ -n $provider ]]; then
 before=$(perl -e "${10}" -- "$provider" "$9") || exit 37
 [[ $before =~ ^[0-9a-f]{64}$ ]] || exit 37
else
 no_process
fi
phase=52
ids=$(containers) || exit 33
phase=53
names=$(volumes) || exit 33
# Bound both argv lists. Larger inventories must refuse, never truncate.
(( ${#names} <= 524288 )) || exit 80
pods() { podman pod ps --no-trunc --filter 'name=^dyna-pod-box_' --format '{{.ID}} {{.Name}}' | sort; }
phase=54
pod_list=$(pods) || exit 33
phase=55
volume_root=$(podman info --format '{{.Store.VolumePath}}') || exit 33
[[ $volume_root == /* && -d $volume_root && $(realpath -e -- "$volume_root") == "$volume_root" ]] || exit 31
printf 'root %s\n' "$volume_root"
if [[ -n $pod_list ]]; then
 while read -r pod name; do
  [[ $pod =~ ^[0-9a-f]{64}$ && $name =~ ^dyna-pod-(box_[A-Za-z0-9]+)$ ]] || exit 33
  printf 'pod %s %s\n' "$pod" "${BASH_REMATCH[1]}"
 done <<< "$pod_list"
fi
disk() { find "$volume_root" -mindepth 1 -maxdepth 1 -name 'dyna-box-*' \( -name $'*\n*' -printf '!\n' -o -printf '%f\n' \) | sort; }
phase=56
on_disk=$(disk) || exit 33
# Deletion by stack label can also select volumes outside the name prefix.
phase=57
tagged=$(podman volume ls --format '{{.Name}}' --filter label=dyna.stack | sort) || exit 33
phase=58
# Only this shell holds the shared locks. A read-only helper can outlive
# timeout, even in the same process group. Close every previous grant before
# invoking anything (including flock for the next descriptor).
held=()
without_locks() (
 for fd in "${held[@]}"; do exec {fd}<&- || exit 72; done
 "$@"
)
# The first namespace operation creates .rotate before it can open the lock
# or touch the workspace. Prove no writer has started, never infer this from
# a failed stat of .lock. Include temporary files and dangling links.
` + namespaceAbsent + `unused_namespace() {
 if podman container exists "$1" </dev/null; then return 1; else [[ $? == 1 ]] || return 1; fi
 namespace_absent "$1"
}
# A pre-rotation volume removal could leave an unregistered directory.
# It is not a volume: guardedNamespaceScript still rejects any use of it.
# Never ignore a listed volume missing on disk, or a stack fragment.
# Pin only existing historical locks; do not initialize a namespace.
# A new writer creates .rotate. Reject it or any other generation change.
detached=()
if [[ $names != "$on_disk" ]]; then
 (( ${#on_disk} <= 524288 )) || exit 80
 listed=()
 if [[ -n $names ]]; then mapfile -t listed <<< "$names"; fi
 i=0
 while IFS= read -r name; do
  if [[ $name == "${listed[i]-}" && -n $name ]]; then i=$((i+1)); continue; fi
  [[ $name =~ ^dyna-box-(box_[0-7][0-9A-HJKMNP-TV-Z]{25})$ ]] || exit 81
  id=${BASH_REMATCH[1]}
  base=$root/locks/box-$id
  [[ -f $base.lock && ! -L $base.lock && -f $base.epoch && ! -L $base.epoch ]] || exit 81
  exec {lock}< "$base.lock" || exit 81
  without_locks flock -sn "$lock" || exit 73
  held+=("$lock")
  IFS= read -r value < "$base.epoch" && [[ $value =~ ^[1-9][0-9]{0,16}$ ]] || exit 81
  detached+=("$id $lock $value")
 done <<< "$on_disk"
 (( i == ${#listed[@]} )) || exit 81
fi
detached_snapshot() {
 local entry id fd epoch base value artifacts
 for entry in "${detached[@]}"; do
  read -r id fd epoch <<< "$entry"
  base=$root/locks/box-$id
  artifacts=("$base".*)
  [[ ${#artifacts[@]} == 2 && ! -L $base.lock && /proc/$$/fd/$fd -ef $base.lock && ! -L $base.epoch && -f $base.epoch ]] || return 1
  IFS= read -r value < "$base.epoch" && [[ $value == "$epoch" ]] || return 1
 done
 podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -e '` + agyVolumeIdentity + `
  my $base = shift;
  for (@ARGV) {
   my ($id) = split;
   print "detached ",volume_identity("$base/dyna-box-$id",0),"\n";
  }' -- "$volume_root" "${detached[@]}" </dev/null
}
expected=
declare -A epochs=() unused=()
selected=()
rows=()
while IFS= read -r name; do
 [[ -n $name ]] || continue
 [[ $name =~ ^dyna-box-(box_[A-Za-z0-9]+)(-[a-z0-9][a-z0-9_-]{0,63})?$ ]] || exit 82
 id=${BASH_REMATCH[1]}
 if [[ -n ${BASH_REMATCH[2]} ]]; then
  expected+="${expected:+$'\n'}$name"
 fi
 base=$root/locks/box-$id
 if [[ $name == "dyna-box-$id" && ! -e $base.lock && ! -L $base.lock ]]; then
  unused[$id]=$(without_locks unused_namespace "$id") || exit 70
  epochs[$id]=pre-epoch
 elif [[ ${epochs[$id]-} == pre-epoch ]]; then
  exit 70 # No stack, not even a volume without a consumer.
 elif [[ -z ${epochs[$id]+yes} ]]; then
  for path in "$base.lock" "$base.rotate" "$base.epoch"; do
   [[ -e $path || -L $path ]] || exit 70
   [[ -f $path && ! -L $path ]] || exit 71
  done
  exec {lock}< "$base.lock" || exit 72
  without_locks flock -sn "$lock" || exit 73
  held+=("$lock")
  exec {rotate}< "$base.rotate" || exit 72
  without_locks flock -sn "$rotate" || exit 73
  held+=("$rotate")
  [[ /proc/$$/fd/$lock -ef $base.lock && /proc/$$/fd/$rotate -ef $base.rotate ]] || exit 74
  IFS= read -r value < "$base.epoch" || exit 75
  [[ $value =~ ^[1-9][0-9]{0,16}$ ]] || exit 76
  epochs[$id]=$value
 fi
 selected+=("$name")
 rows+=("$id $name ${epochs[$id]}")
done <<< "$names"
[[ $expected == "$tagged" ]] || exit 83
# Keep all namespace locks while inspecting one exact set. The projection
# stays on this host. A partial command, duplicate or missing row is failure.
volume_identities() {
 local format='[{{json .Name}},{{json .Driver}},{{len .Options}},{{json .Mountpoint}},{{json (index .Labels "dyna.stack")}}]'
 podman volume inspect --format "$format" -- "${selected[@]}" </dev/null |
  podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -MJSON::PP=decode_json,encode_json -e '` + agyVolumeIdentity + `
   use strict;
   use warnings FATAL => "all";
   my $base = shift;
   my $limit = 8*1024*1024;
   my $n = read(STDIN,my $input,$limit+1);
   exit 85 unless defined $n;
   exit 80 unless $n <= $limit && eof(STDIN);
   my %meta;
   chomp $input;
   for (split /\n/,$input,1+@ARGV) {
    my $row = eval { decode_json($_) };
    exit 86 unless ref($row) eq "ARRAY" && @$row == 5 && defined $row->[0] && !exists $meta{$row->[0]};
    $meta{$row->[0]} = $row;
   }
   exit 87 if keys(%meta) < @ARGV;
   exit 86 unless keys(%meta) == @ARGV;
   for (@ARGV) {
    my ($id,$name) = split;
    my $row = delete $meta{$name} or exit 87;
    my $owner = $name eq "dyna-box-$id" ? "" : $id;
    my $path = "$base/$name/_data";
    utf8::decode($path) or exit 88;
    exit 88 unless encode_json($row) eq encode_json([$name,"local",0,$path,$owner]);
    print volume_identity("$base/$name",1),"\n";
   }' -- "$volume_root" "${rows[@]}" || {
   # A failed producer can look like missing rows. SIGPIPE instead can
   # result from the bounded reader refusing its input early.
   rc=("${PIPESTATUS[@]}")
   (( rc[0] == 0 || rc[0] == 141 && rc[1] != 0 )) || exit 84
   case ${rc[1]} in
    33) exit 89;; # Shared no-follow directory checks.
    80|86|87|88) exit "${rc[1]}";;
    *) exit 85;;
   esac
  }
}
inspect_locked() {
trap timed_out TERM
phase=59
if (( ${#detached[@]} )); then
 old=$(detached_snapshot) || exit 81
 mapfile -t prior <<< "$old"
 (( ${#prior[@]} == ${#detached[@]} )) || exit 81
 printf '%s\n' "$old"
fi
if (( ${#selected[@]} )); then
 identities=$(volume_identities) || exit $?
 mapfile -t identity <<< "$identities" || exit 90
 (( ${#identity[@]} == ${#rows[@]} )) || exit 90
 for i in "${!rows[@]}"; do
  [[ ${identity[i]} =~ ^[0-9]+:[0-9]+(:[0-9]+:[0-9]+:[0-9]+)?$ ]] || exit 90
  printf 'volume %s %s\n' "${rows[i]}" "${identity[i]}"
 done
fi
phase=60
all=()
found=0
while IFS= read -r id; do
 [[ -n $id ]] || continue
 [[ $id =~ ^[0-9a-f]{64}$ ]] || exit 33
 if [[ $id == "$provider" ]]; then
  found=$((found+1))
 else
  all+=("$id")
  printf 'id %s\n' "$id"
 fi
done <<< "$ids"
[[ -z $provider || $found == 1 ]] || exit 37
if (( ${#all[@]} )); then
 format='` + agyContainerFormat + `'
 first=$(podman container inspect --format "$format" -- "${all[@]}") || exit 38
 phase=61
 # Decode the same projection that is repeated and checked by the engine.
 bind_view='` + agyBindSources + `'
 # Any ordinary bind could be cold only in the Podman namespace. The
 # first line of a cold observation pins local IDs; all remaining lines
 # (including the device and subtree joins) must agree across views.
 binds() { "$@" perl -e "$bind_view" -- "$mount" "${#first}" "$root" "$volume_root" "$#" <<< "$first"; }
 sources=$(binds) || exit 38
 foreign=
 if [[ $sources == cold:* || $'\n'$sources == *$'\n'B/* ]]; then
  peer=$(binds podman unshare) || exit 38
  if [[ $sources == cold:* ]]; then
   [[ $peer == cold:* && ${sources#*$'\n'} == "${peer#*$'\n'}" ]] || exit 38
   foreign=$peer
  else
   [[ $sources == "$peer" ]] || exit 38
  fi
 fi
 witness=
 share_view='` + agyShareView + `'
 observe_share() {
  local peer
  peer=$(podman unshare perl -e "$share_view" -- "$mount" "$EUID" </dev/null) || return 1
  [[ -n $peer ]] && perl -e "$share_view" -- "$mount" "$EUID" "$peer" "$approval" "$binary" "$share_socket" "$share_cache" </dev/null
 }
 if [[ $'\n'$sources == *$'\n'S/* ]]; then
  witness=$(observe_share) && [[ -n $witness ]] || exit 91
 fi
 if [[ -n $witness || -n $foreign ]]; then
  # Bracket two identical container observations with the live mount.
  sample=$(podman container inspect --format "$format" -- "${all[@]}") || exit 38
  [[ $first == "$sample" ]] || exit 36
 fi
 # Keep the resolver in its own pipeline child. A hung filesystem must
 # not hold the shell that reports timeout and releases the namespace locks.
 [[ $'\n'$sources == *$'\n'complete ]] || exit 38
 printf '%s\n' "$sources" | while IFS= read -r row; do
  case $row in
   complete) break;;
   S/*) [[ -n $witness ]] || exit 91; [[ $witness == local ]] || continue;;
   cold:*|F*) [[ -n $foreign ]] || exit 38; continue;;
   B/*) ;;
   *) exit 38;;
  esac
  source=${row:1}
  resolved=$(realpath -m -- "$source") && [[ $resolved == "$source" ]] || exit 38
  case "$source" in
   "$root/agy/antigravity"|"$root/agy/accounts/main") ;;
   "$root/agy"|"$root/agy/"*) exit 38;;
  esac
 done || exit 38
 phase=62
 last=$(podman container inspect --format "$format" -- "${all[@]}") || exit 38
 [[ $first == "$last" ]] || exit 36
 if [[ -n $witness ]]; then
  again=$(observe_share) && [[ $again == "$witness" ]] || exit 91
 fi
 if [[ -n $foreign ]]; then
  again=$(binds) && [[ $again == "$sources" ]] || exit 38
  again=$(binds podman unshare) && [[ $again == "$foreign" ]] || exit 38
 fi
 printf '%s\n' "$first"
fi
phase=63
end_ids=$(containers) || exit 33
phase=64
end_names=$(volumes) || exit 33
phase=65
end_disk=$(disk) || exit 33
phase=66
end_pods=$(pods) || exit 33
[[ $pod_list == "$end_pods" && $ids == "$end_ids" && $names == "$end_names" && $on_disk == "$end_disk" ]] || exit 36
if (( ${#detached[@]} )); then
 current=$(detached_snapshot) && [[ $current == "$old" ]] || exit 36
fi
phase=67
if [[ -n $provider ]]; then
 after=$(perl -e "${10}" -- "$provider" "$9") || exit 37
 [[ $before == "$after" ]] || exit 37
else
 no_process
fi
if (( ${#unused[@]} )); then
 phase=59
 # Repeat just the unlocked primaries, including no-follow state lookups.
 repeat=() repeat_rows=() expected_identity=()
 for i in "${!rows[@]}"; do
  [[ ${rows[i]} == *' pre-epoch' ]] || continue
  repeat+=("${selected[i]}")
  repeat_rows+=("${rows[i]}")
  expected_identity+=("${identity[i]}")
 done
 selected=("${repeat[@]}") rows=("${repeat_rows[@]}")
 again=$(volume_identities) || exit $?
 [[ $again == "$(printf '%s\n' "${expected_identity[@]}")" ]] || exit 36
 phase=58
 for id in "${!unused[@]}"; do
  again=$(unused_namespace "$id") || exit 36
  [[ $again == "${unused[$id]}" ]] || exit 36
 done
fi
printf 'complete %s\n' "$2"
if [[ -n $provider ]]; then printf 'provider %s\n' "$after"; fi
}
# Wait in the foreground through the final observation. Only the child
# knows the current phase; do not append a stale namespace marker on TERM.
trap 'exit 124' TERM
without_locks inspect_locked "$@"
exit "$?"`

// SetAgyWorkspaces supplies the local ownership check for an inventory. A
// driver without it can only prove ordinary, fully fenced generations.
func (h *Host) SetAgyWorkspaces(read func(context.Context) (box.AgyWorkspaces, error)) {
	h.agyWorkspaces = read
}

// AgyInspection keeps only a link to the inspected socket, not the driver
// lock. The caller must release it on every exit from the inventory batch.
type AgyInspection struct {
	Retained   []box.RetainedNamespace
	host       *Host
	generation uint64
	socket     string
}

// Current checks the registered driver and the master's inode again after
// the other hosts have answered. It never opens or restores a connection.
func (i AgyInspection) Current(h *Host) bool {
	return h != nil && i.host == h && !h.forgotten.Load() && h.Generation() == i.generation && h.sameMaster(i.socket)
}

func (i AgyInspection) Release() { _ = os.Remove(i.socket) }

// InspectAgy is read-only. A successful inspection returns all inert, still
// present legacy generations. It is not a launch proof or authority to touch
// any of those generations.
func (h *Host) InspectAgy(ctx context.Context, destination, cutover string) (AgyInspection, error) {
	if err := h.lock(ctx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return AgyInspection{}, inventoryTimeout("gate")
		}
		return AgyInspection{}, err
	}
	defer h.unlock()
	if h.agyAdmission != nil {
		a, release, err := h.readRegistration(ctx, false)
		if err != nil {
			return AgyInspection{}, errUnproven
		}
		defer release()
		if a.ExecOnly {
			return AgyInspection{}, errInventoryExecOnly
		}
	}
	ssh, err := h.registeredMaster(destination)
	if err != nil {
		return AgyInspection{}, err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return AgyInspection{}, errUnproven
	}
	inspection := AgyInspection{host: h, generation: h.Generation(), socket: socket}
	inspection.Retained, err = h.inspectAgy(ctx, ssh, cutover, ProviderProof{})
	if err == nil && !inspection.Current(h) {
		err = errUnproven
	}
	if err != nil {
		inspection.Release()
		return AgyInspection{}, err
	}
	return inspection, nil
}

func (h *Host) inspectAgy(ctx context.Context, ssh []string, cutover string, proof ProviderProof) ([]box.RetainedNamespace, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, remoteCancelKey{}, false)
	var before box.AgyWorkspaces
	if h.agyWorkspaces != nil {
		var err error
		before, err = h.agyWorkspaces(ctx)
		if err != nil {
			return nil, errInventoryNamespace
		}
	}
	// Killing the local SSH on cancellation need not stop its remote child.
	// Bound the command group too, allowing time to kill it and frame the reply.
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	budget := remaining - min(remaining/2, 1500*time.Millisecond)
	if budget < time.Millisecond {
		return nil, context.DeadlineExceeded
	}
	layout := box.Layout{HostData: h.dataDir}
	approval := h.legacyShareApproval()
	args := []string{"timeout", "-k", "1s", fmt.Sprintf("%.3fs", budget.Seconds()), "bash", "-c", agyRetainedScript, "dyna-agy-retained", h.dataDir, cutover, layout.HostShareMount(), approval, layout.HostBinary(), layout.HostShareSocket(), layout.HostShareCache()}
	if proof != (ProviderProof{}) {
		args = append(args, proof.id, proof.launch, providerObservation)
	}
	out, err := h.executeFrame(ctx, ssh, nil, args...)
	if err == nil && approval != h.legacyShareApproval() {
		return nil, inventoryFailure{"share-mount", "room share approval changed during inventory"}
	}
	if err != nil {
		var exit remoteExit
		if !errors.As(err, &exit) {
			if ctx.Err() == context.DeadlineExceeded {
				return nil, inventoryTimeout("transport")
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errInventoryTransport
		}
		switch exit {
		case 31, 125, 126, 127:
			return nil, inventoryFailure{"prerequisites", "host inspection tools or storage are unavailable"}
		case 32:
			return nil, inventoryFailure{"process", "legacy agy process remains"}
		case 33:
			return nil, errInventorySnapshot
		case 34:
			return nil, errInventoryNamespace
		case 70, 71, 72, 73, 74, 75, 76:
			stages := [...]string{"namespace-missing", "namespace-unsafe", "namespace-open", "namespace-busy", "namespace-identity", "namespace-epoch-read", "namespace-epoch-invalid"}
			return nil, inventoryFailure{stages[exit-70], errInventoryNamespace.detail}
		case 35:
			return nil, errInventoryVolume
		case 36:
			return nil, inventoryFailure{"changed", "container or volume inventory changed during verification"}
		case 37:
			return nil, errProviderProof
		case 38:
			return nil, errInventoryContainer
		case 39:
			return nil, inventoryFailure{"process", "could not check for a legacy agy process"}
		case 40:
			return nil, inventoryFailure{"data-root", "Dyna data directory is missing or noncanonical"}
		case 41:
			return nil, inventoryFailure{"podman-absent", "Podman is unavailable"}
		case 80:
			return nil, inventoryFailure{"volume-limit", "volume selection or metadata exceeds the inventory limit"}
		case 81:
			return nil, inventoryFailure{"volume-disk", "listed and on-disk volume names do not match"}
		case 82:
			return nil, inventoryFailure{"volume-name", "unrecognized workspace volume name"}
		case 83:
			return nil, inventoryFailure{"volume-labels", "stack labels do not match the expected volume set"}
		case 84:
			return nil, inventoryFailure{"volume-inspect", "Podman could not inspect the selected volumes"}
		case 85:
			return nil, inventoryFailure{"volume-unshare", "could not run the volume metadata check in the user namespace"}
		case 86:
			return nil, inventoryFailure{"volume-rows", "invalid, duplicate or extra volume metadata rows"}
		case 87:
			return nil, inventoryFailure{"volume-missing", "missing metadata for a selected volume"}
		case 88:
			return nil, inventoryFailure{"volume-metadata", "volume driver, options, mountpoint or owner did not match"}
		case 89:
			return nil, inventoryFailure{"volume-directory", "could not verify volume directories without following links"}
		case 90:
			return nil, errInventoryOutput
		case 91:
			return nil, inventoryFailure{"share-mount", "could not verify the live room share mount"}
		case 124, 137:
			// A marker can only refine a timeout, never change its outcome.
			for code, name := range inventoryPhases {
				if bytes.HasSuffix(out, []byte(fmt.Sprintf("\x00DYNA-AGY:%d\x00", code))) {
					return nil, inventoryTimeout(name)
				}
			}
			return nil, context.DeadlineExceeded
		default:
			return nil, errors.New("could not prove ownership and isolation of the complete host inventory")
		}
	}
	if proof != (ProviderProof{}) {
		var ok bool
		out, ok = bytes.CutSuffix(out, []byte("provider "+proof.observation+"\n"))
		if !ok {
			return nil, errProviderProof
		}
	}
	if before.Begun || len(before.Owners) != 0 {
		after, err := h.agyWorkspaces(ctx)
		if err != nil || before.Begun != after.Begun || !maps.Equal(before.Retained, after.Retained) {
			return nil, errInventoryNamespace
		}
		maps.DeleteFunc(before.Owners, func(id contract.BoxID, w box.AgyWorkspace) bool { return after.Owners[id] != w })
	}
	return retainedNamespaces(out, h.dataDir, cutover, before)
}

var inventoryPhases = map[int]string{
	50: "prerequisites", 51: "process", 52: "ps", 53: "volume-list",
	54: "pod-list", 55: "info", 56: "disk", 57: "labels",
	58: "namespace", 59: "volume-bulk", 60: "container", 61: "mount",
	62: "container-repeat", 63: "ps-final", 64: "volume-list-final", 65: "disk-final",
	66: "pod-list-final", 67: "process-final",
}

func inventoryTimeout(phase string) error {
	return fmt.Errorf("%w: %w", inventoryFailure{"deadline-" + phase, "host inventory: " + phase}, context.DeadlineExceeded)
}

type inventoryFailure struct{ stage, detail string }

func (e inventoryFailure) Error() string { return e.detail }

// InventoryStage projects only a fixed phase, never host output, paths or
// diagnostics from a wrapped error. A nonempty stage is always a refusal.
func InventoryStage(err error) string {
	var failure inventoryFailure
	switch {
	case err == nil:
		return ""
	case errors.As(err, &failure):
		return failure.stage
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, errUnproven):
		return "master"
	case errors.Is(err, errProviderProof):
		return "provider"
	default:
		return "unclassified"
	}
}

var (
	errInventoryExecOnly  = inventoryFailure{"exec-only-store", "exec-only host has no verified Podman store"}
	errInventoryTransport = inventoryFailure{"transport", "could not receive a complete host inventory"}
	errInventorySnapshot  = inventoryFailure{"snapshot", "could not list the complete host inventory"}
	errInventoryNamespace = inventoryFailure{"namespace", "box namespace is busy or unverified"}
	errInventoryOutput    = inventoryFailure{"volume-output", "missing or invalid volume identity output"}
	errInventoryVolume    = inventoryFailure{"volume", "could not prove volume ownership and identity in the complete host inventory"}
	errInventoryContainer = inventoryFailure{"container", "could not prove container ownership and mount isolation in the complete host inventory"}
	containerID           = regexp.MustCompile(`^[0-9a-f]{64}$`)
	volumeIdentity        = regexp.MustCompile(`^([0-9]+:[0-9]+)(:[0-9]+:[0-9]+:[0-9]+)?$`)
)

type agyContainer struct {
	ID, Name, Pod, Status, Restart string
	Box, Stack                     contract.BoxID
	PID                            int
	Infra                          bool
	Mounts                         []struct {
		Type, Source, Destination, Name string
		RW                              bool
	}
}

type agyGeneration struct {
	box.RetainedNamespace
	state, program, account, active, main, infra bool
	stackVolume, stopped                         bool
	pod                                          string
	metadata                                     bytes.Buffer
}

// A volume alone is possible after container-only cleanup. A container alone
// is not: the main mount and every Compose member must resolve to this box.
func retainedNamespaces(out []byte, root, cutover string, workspace box.AgyWorkspaces) ([]box.RetainedNamespace, error) {
	body, ok := bytes.CutSuffix(out, []byte("complete "+cutover+"\n"))
	if !ok {
		return nil, errInventoryTransport
	}
	first, body, ok := bytes.Cut(body, []byte("\n"))
	volumeRoot, found := strings.CutPrefix(string(first), "root ")
	if !ok || !found || !filepath.IsAbs(volumeRoot) || volumeRoot != filepath.Clean(volumeRoot) || overlaps(volumeRoot, filepath.Join(root, "agy")) {
		return nil, errInventorySnapshot
	}
	boxes := map[contract.BoxID]*agyGeneration{}
	volumes := map[string]contract.BoxID{}
	physical := map[string]bool{}
	ids := map[string]bool{}
	pods := map[string]contract.BoxID{}
	names := map[string]bool{}
	for line := range bytes.Lines(body) {
		switch {
		case bytes.HasPrefix(line, []byte("pod ")):
			parts := strings.Fields(string(line))
			if len(parts) != 3 || pods[parts[1]] != "" {
				return nil, errInventorySnapshot
			}
			pods[parts[1]] = contract.BoxID(parts[2])
		case bytes.HasPrefix(line, []byte("detached ")):
			key := strings.TrimSuffix(string(line[len("detached "):]), "\n")
			if m := volumeIdentity.FindStringSubmatch(key); len(m) == 0 || m[2] != "" || physical[key] {
				return nil, errInventorySnapshot
			}
			physical[key] = true // not in volumes or boxes: no consumer may claim it
		case bytes.HasPrefix(line, []byte("volume ")):
			parts := strings.Fields(string(line))
			if len(parts) != 5 {
				return nil, errInventoryOutput
			}
			id, name := contract.BoxID(parts[1]), parts[2]
			identity := volumeIdentity.FindStringSubmatch(parts[4])
			if len(identity) == 0 {
				return nil, errInventoryOutput
			}
			if physical[identity[1]] || volumes[name] != "" {
				return nil, inventoryFailure{"volume-alias", "duplicate volume name or physical identity"}
			}
			physical[identity[1]] = true
			volumes[name] = id
			if parts[3] == "pre-epoch" {
				if !workspace.Begun && workspace.Owners[id].Box != id || name != "dyna-box-"+string(id) || identity[2] != "" || names[string(id)] {
					return nil, errInventoryNamespace
				}
				// Reserve the name but never publish a generation. A pod, labelled
				// container or volume consumer must resolve to a real generation.
				names[string(id)] = true
				continue
			}
			epoch, err := strconv.ParseUint(parts[3], 10, 64)
			if err != nil || epoch == 0 {
				return nil, errInventoryNamespace
			}
			g := boxes[id]
			if g == nil {
				if name != "dyna-box-"+string(id) {
					return nil, inventoryFailure{"volume-parent", "stack volume is missing its primary workspace volume"}
				}
				g = &agyGeneration{RetainedNamespace: box.RetainedNamespace{Box: id, Epoch: epoch}}
				boxes[id] = g
			}
			if g.Epoch != epoch {
				return nil, errInventoryNamespace
			}
			g.state = g.state || identity[2] != ""
			g.stackVolume = g.stackVolume || name != "dyna-box-"+string(id)
			g.metadata.Write(line)
		case bytes.HasPrefix(line, []byte("id ")):
			id := strings.TrimSuffix(string(line[3:]), "\n")
			if _, seen := ids[id]; seen || !containerID.MatchString(id) {
				return nil, errInventorySnapshot
			}
			ids[id] = true
		default:
			var c agyContainer
			if json.Unmarshal(line, &c) != nil || !ids[c.ID] || c.Name == "" || names[c.Name] || c.Mounts == nil {
				return nil, errInventoryContainer
			}
			ids[c.ID] = false
			names[c.Name] = true
			id := c.Box
			if id == "" {
				id = c.Stack
			}
			if c.Pod != "" {
				if !containerID.MatchString(c.Pod) || pods[c.Pod] != id {
					return nil, errInventoryContainer
				}
			}
			g := boxes[id]
			if id != "" && g == nil {
				return nil, errInventoryContainer
			}
			if g != nil {
				switch {
				case c.Box != "":
					if c.Stack != "" || c.Name != string(id) || c.Infra {
						return nil, errInventoryContainer
					}
					g.main = true
					g.stopped = c.Status == "exited" || c.Status == "stopped"
				case c.Infra:
					if c.Pod == "" || c.Name != box.PodName(id)+"-infra" {
						return nil, errInventoryContainer
					}
					g.infra = true
				default:
					if c.Pod == "" || !strings.HasPrefix(c.Name, box.SidecarName(id, "")) {
						return nil, errInventoryContainer
					}
				}
				if (g.pod != "" || g.main && c.Box == "") && g.pod != c.Pod {
					return nil, errInventoryContainer
				}
				g.pod = c.Pod
				stopped := c.Status == "exited" || c.Status == "stopped" || c.Status == "created" || c.Status == "configured"
				inert := c.Restart == "" || c.Restart == "no" || c.Restart == "none"
				g.active = g.active || !stopped || !inert || c.PID != 0
				g.metadata.Write(line)
			}
			if !checkAgyMounts(c, g, volumes, root, volumeRoot) {
				return nil, errInventoryContainer
			}
		}
	}
	for _, missing := range ids {
		if missing {
			return nil, errInventoryContainer
		}
	}
	for pod, id := range pods {
		if g := boxes[id]; g == nil || g.pod != pod || !g.infra {
			return nil, errInventoryContainer
		}
	}
	var retained []box.RetainedNamespace
	for _, g := range boxes {
		if !g.state && !g.program && !g.account {
			continue
		}
		if g.active {
			return nil, inventoryFailure{"active", "a legacy agy namespace has an active or restartable consumer"}
		}
		if g.pod != "" && !g.main {
			return nil, errInventoryContainer
		}
		// A stopped definition alone is not a workspace with legacy state.
		// Leave it bound to its session: the mount guard still refuses to
		// start, exec or recreate it until the owner retires the definition.
		if !g.state && g.program && g.account && g.stopped && g.pod == "" && !g.stackVolume && workspace.AllowBindOnly(g.Box) {
			continue
		}
		g.Digest = fmt.Sprintf("%x", sha256.Sum256(g.metadata.Bytes()))
		retained = append(retained, g.RetainedNamespace)
	}
	slices.SortFunc(retained, func(a, b box.RetainedNamespace) int { return strings.Compare(string(a.Box), string(b.Box)) })
	return retained, nil
}

func checkAgyMounts(c agyContainer, g *agyGeneration, volumes map[string]contract.BoxID, root, volumeRoot string) bool {
	layout := box.Layout{HostData: root}
	agy := filepath.Join(root, "agy")
	main := false
	for _, m := range c.Mounts {
		src, dest := m.Source, m.Destination
		if !filepath.IsAbs(dest) || filepath.Clean(dest) != dest {
			return false
		}
		if m.Type == "tmpfs" && src == "" && !overlaps(dest, "/opt/agy") && !overlaps(dest, "/box/state/agy") {
			continue
		}
		if !filepath.IsAbs(src) || filepath.Clean(src) != src || strings.ContainsAny(src, "\n\r") {
			return false
		}
		switch m.Type {
		case "volume":
			owner := volumes[m.Name]
			if owner != "" {
				if g == nil || owner != g.Box || src != filepath.Join(volumeRoot, m.Name, "_data") {
					return false
				}
				if m.Name == "dyna-box-"+string(owner) {
					if c.Box != owner || dest != "/box" || main {
						return false
					}
					main = true
				}
			} else if !filepath.IsLocal(m.Name) || filepath.Base(m.Name) != m.Name || strings.HasPrefix(m.Name, "dyna-box-") || src != filepath.Join(volumeRoot, m.Name, "_data") {
				return false
			}
		case "bind":
			if overlaps(src, volumeRoot) {
				return false
			}
		default:
			return false
		}
		if overlaps(src, agy) || overlaps(dest, "/opt/agy") || overlaps(dest, "/box/state/agy") && dest != "/box" {
			program := src == layout.HostAgyBinary() && dest == box.AgyBinary
			account := src == layout.HostAgyAccount() && dest == contract.AgyGeminiDir
			if g == nil || c.Box == "" || m.Type != "bind" || m.RW || !program && !account {
				return false
			}
			if program && g.program || account && g.account {
				return false
			}
			g.program = g.program || program
			g.account = g.account || account
		}
	}
	return c.Box == "" || main
}

func overlaps(a, b string) bool {
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
