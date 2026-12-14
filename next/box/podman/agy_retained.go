package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

// Only ownership and mount metadata leave the host. In particular never send
// an entire inspect object (environment, arguments, mount options and labels).
// Keep every existing namespace locked through both container observations;
// never create a lock, rotate one or recover a previous command for a proof.
const agyRetainedScript = `set -euo pipefail
export LC_ALL=C
root=$1
containers() { podman ps -aq --no-trunc | sort; }
volumes() { podman volume ls --format '{{.Name}}' --filter 'name=^dyna-box-' | sort; }
no_process() {
 if pgrep -f '^/opt/agy/antigravity([[:space:]]|$)' >/dev/null; then exit 32; else [[ $? == 1 ]] || exit 33; fi
}
# Only the opaque launch fingerprint and immutable ID cross to the host.
# The expected observation stays with the engine. Bracket the inventory
# with process and isolation samples; an absent/duplicate subject is loss.
provider=${3:-}
if [[ -n $provider ]]; then
 before=$(perl -e "$5" -- "$provider" "$4") || exit 37
 [[ $before =~ ^[0-9a-f]{64}$ ]] || exit 37
else
 no_process
fi
ids=$(containers)
names=$(volumes)
# Bound both argv lists. Larger inventories must refuse, never truncate.
(( ${#names} <= 524288 )) || exit 33
pods() { podman pod ps --no-trunc --filter 'name=^dyna-pod-box_' --format '{{.ID}} {{.Name}}' | sort; }
pod_list=$(pods)
volume_root=$(podman info --format '{{.Store.VolumePath}}')
[[ $volume_root == /* && -d $volume_root && -d $root && $(realpath -e -- "$volume_root") == "$volume_root" && $(realpath -e -- "$root") == "$root" ]] || exit 33
printf 'root %s\n' "$volume_root"
if [[ -n $pod_list ]]; then
 while read -r pod name; do
  [[ $pod =~ ^[0-9a-f]{64}$ && $name =~ ^dyna-pod-(box_[A-Za-z0-9]+)$ ]] || exit 33
  printf 'pod %s %s\n' "$pod" "${BASH_REMATCH[1]}"
 done <<< "$pod_list"
fi
disk() { find "$volume_root" -mindepth 1 -maxdepth 1 -name 'dyna-box-*' -printf '%f\n' | sort; }
on_disk=$(disk)
[[ $names == "$on_disk" ]] || exit 33
# Deletion by stack label can also select volumes outside the name prefix.
tagged=$(podman volume ls --format '{{.Name}}' --filter label=dyna.stack | sort)
expected=
declare -A epochs=()
selected=()
rows=()
while IFS= read -r name; do
 [[ -n $name ]] || continue
 [[ $name =~ ^dyna-box-(box_[A-Za-z0-9]+)(-[a-z0-9][a-z0-9_-]{0,63})?$ ]] || exit 33
 id=${BASH_REMATCH[1]}
 if [[ -n ${BASH_REMATCH[2]} ]]; then
  expected+="${expected:+$'\n'}$name"
 fi
 if [[ -z ${epochs[$id]+yes} ]]; then
  base=$root/locks/box-$id
  for path in "$base.lock" "$base.rotate" "$base.epoch"; do [[ -f $path && ! -L $path ]] || exit 34; done
  exec {lock}< "$base.lock" {rotate}< "$base.rotate"
  flock -sn "$lock" && flock -sn "$rotate" && [[ /proc/$$/fd/$lock -ef $base.lock && /proc/$$/fd/$rotate -ef $base.rotate ]] || exit 34
  IFS= read -r value < "$base.epoch" || exit 34
  [[ $value =~ ^[1-9][0-9]{0,16}$ ]] || exit 34
  epochs[$id]=$value
 fi
 selected+=("$name")
 rows+=("$id $name ${epochs[$id]}")
done <<< "$names"
[[ $expected == "$tagged" ]] || exit 33
# Keep all namespace locks while inspecting one exact set. The projection
# stays on this host. A partial command, duplicate or missing row is failure.
if (( ${#selected[@]} )); then
 format='[{{json .Name}},{{json .Driver}},{{len .Options}},{{json .Mountpoint}},{{json (index .Labels "dyna.stack")}}]'
 identities=$(podman volume inspect --format "$format" -- "${selected[@]}" </dev/null 2>/dev/null |
  podman unshare perl -MFcntl=:DEFAULT -MErrno=ENOENT -MJSON::PP=decode_json,encode_json -e '` + agyVolumeIdentity + `
   use strict;
   use warnings FATAL => "all";
   my $base = shift;
   my $limit = 8*1024*1024;
   my $n = read(STDIN,my $input,$limit+1);
   exit 33 unless defined $n && $n <= $limit && eof(STDIN);
   my %meta;
   chomp $input;
   for (split /\n/,$input,1+@ARGV) {
    my $row = decode_json($_);
    exit 33 unless @$row == 5 && !exists $meta{$row->[0]};
    $meta{$row->[0]} = $row;
   }
   exit 33 unless keys(%meta) == @ARGV;
   for (@ARGV) {
    my ($id,$name) = split;
    my $row = delete $meta{$name} or exit 33;
    my $owner = $name eq "dyna-box-$id" ? "" : $id;
    my $path = "$base/$name/_data";
    utf8::decode($path) or exit 33;
    exit 33 unless encode_json($row) eq encode_json([$name,"local",0,$path,$owner]);
    print volume_identity("$base/$name",1),"\n";
   }' -- "$volume_root" "${rows[@]}" 2>/dev/null) || exit 33
 mapfile -t identity <<< "$identities"
 (( ${#identity[@]} == ${#rows[@]} )) || exit 33
 for i in "${!rows[@]}"; do
  [[ ${identity[i]} =~ ^[0-9]+:[0-9]+(:[0-9]+:[0-9]+:[0-9]+)?$ ]] || exit 33
  printf 'volume %s %s\n' "${rows[i]}" "${identity[i]}"
 done
fi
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
 format='{"ID":{{json .ID}},"Name":{{json .Name}},"Box":{{json (index .Config.Labels "dyna.box")}},"Stack":{{json (index .Config.Labels "dyna.stack")}},"Pod":{{json .Pod}},"Infra":{{json .IsInfra}},"Status":{{json .State.Status}},"PID":{{.State.Pid}},"Restart":{{json .HostConfig.RestartPolicy.Name}},"Mounts":[{{range $i,$m := .Mounts}}{{if $i}},{{end}}{"Type":{{json .Type}},"Source":{{json .Source}},"Destination":{{json .Destination}},"Name":{{json .Name}},"RW":{{.RW}}}{{end}}]}'
 first=$(podman container inspect --format "$format" -- "${all[@]}")
 # A bind alias cannot be classified by its spelling. Do not descend into it.
 podman container inspect --format '{{range .Mounts}}{{if eq .Type "bind"}}{{printf "%s\x00" .Source}}{{end}}{{end}}' -- "${all[@]}" |
  while IFS= read -r -d '' source; do
   source=${source##*$'\n'}
   [[ $source == /* && $(realpath -m -- "$source") == "$source" ]] || exit 33
   case "$source" in
    "$root/agy/antigravity"|"$root/agy/accounts/main") ;;
    "$root/agy"|"$root/agy/"*) exit 32;;
   esac
  done
 last=$(podman container inspect --format "$format" -- "${all[@]}")
 [[ $first == "$last" ]] || exit 36
 printf '%s\n' "$first"
fi
end_ids=$(containers)
end_names=$(volumes)
end_disk=$(disk)
end_pods=$(pods)
[[ $pod_list == "$end_pods" && $ids == "$end_ids" && $names == "$end_names" && $names == "$end_disk" ]] || exit 36
if [[ -n $provider ]]; then
 after=$(perl -e "$5" -- "$provider" "$4") || exit 37
 [[ $before == "$after" ]] || exit 37
else
 no_process
fi
printf 'complete %s\n' "$2"
if [[ -n $provider ]]; then printf 'provider %s\n' "$after"; fi`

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
	return h != nil && i.host == h && h.Generation() == i.generation && h.sameMaster(i.socket)
}

func (i AgyInspection) Release() { _ = os.Remove(i.socket) }

// InspectAgy is read-only. A successful inspection returns all inert, still
// present legacy generations. It is not a launch proof or authority to touch
// any of those generations.
func (h *Host) InspectAgy(ctx context.Context, destination, cutover string) (AgyInspection, error) {
	if err := h.lock(ctx); err != nil {
		return AgyInspection{}, err
	}
	defer h.unlock()
	ssh, err := h.registeredMaster(destination)
	if err != nil {
		return AgyInspection{}, err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return AgyInspection{}, err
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
	args := []string{"bash", "-c", agyRetainedScript, "dyna-agy-retained", h.dataDir, cutover}
	if proof != (ProviderProof{}) {
		args = append(args, proof.id, proof.launch, providerObservation)
	}
	out, err := h.executeFrame(ctx, ssh, nil, args...)
	if err != nil {
		var exit remoteExit
		if errors.As(err, &exit) {
			switch exit {
			case 32:
				return nil, errors.New("legacy agy process remains")
			case 34:
				return nil, errors.New("box namespace is busy or unverified")
			case 37:
				return nil, errProviderProof
			case 36:
				return nil, errors.New("container or volume inventory changed during verification")
			}
		}
		return nil, errAgyInventory
	}
	if proof != (ProviderProof{}) {
		var ok bool
		out, ok = bytes.CutSuffix(out, []byte("provider "+proof.observation+"\n"))
		if !ok {
			return nil, errProviderProof
		}
	}
	return retainedNamespaces(out, h.dataDir, cutover)
}

var (
	errAgyInventory = errors.New("could not prove ownership and isolation of the complete host inventory")
	containerID     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	volumeIdentity  = regexp.MustCompile(`^([0-9]+:[0-9]+)(:[0-9]+:[0-9]+:[0-9]+)?$`)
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
	legacy, active, main, infra bool
	pod                         string
	metadata                    bytes.Buffer
}

// A volume alone is possible after container-only cleanup. A container alone
// is not: the main mount and every Compose member must resolve to this box.
func retainedNamespaces(out []byte, root, cutover string) ([]box.RetainedNamespace, error) {
	body, ok := bytes.CutSuffix(out, []byte("complete "+cutover+"\n"))
	if !ok {
		return nil, errAgyInventory
	}
	first, body, ok := bytes.Cut(body, []byte("\n"))
	volumeRoot, found := strings.CutPrefix(string(first), "root ")
	if !ok || !found || !filepath.IsAbs(volumeRoot) || volumeRoot != filepath.Clean(volumeRoot) || overlaps(volumeRoot, filepath.Join(root, "agy")) {
		return nil, errAgyInventory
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
				return nil, errAgyInventory
			}
			pods[parts[1]] = contract.BoxID(parts[2])
		case bytes.HasPrefix(line, []byte("volume ")):
			parts := strings.Fields(string(line))
			if len(parts) != 5 {
				return nil, errAgyInventory
			}
			id, name := contract.BoxID(parts[1]), parts[2]
			epoch, err := strconv.ParseUint(parts[3], 10, 64)
			identity := volumeIdentity.FindStringSubmatch(parts[4])
			if err != nil || epoch == 0 || len(identity) == 0 || physical[identity[1]] || volumes[name] != "" {
				return nil, errAgyInventory
			}
			physical[identity[1]] = true
			volumes[name] = id
			g := boxes[id]
			if g == nil {
				if name != "dyna-box-"+string(id) {
					return nil, errAgyInventory
				}
				g = &agyGeneration{RetainedNamespace: box.RetainedNamespace{Box: id, Epoch: epoch}}
				boxes[id] = g
			}
			if g.Epoch != epoch {
				return nil, errAgyInventory
			}
			g.legacy = g.legacy || identity[2] != ""
			g.metadata.Write(line)
		case bytes.HasPrefix(line, []byte("id ")):
			id := strings.TrimSuffix(string(line[3:]), "\n")
			if _, seen := ids[id]; seen || !containerID.MatchString(id) {
				return nil, errAgyInventory
			}
			ids[id] = true
		default:
			var c agyContainer
			if json.Unmarshal(line, &c) != nil || !ids[c.ID] || c.Name == "" || names[c.Name] || c.Mounts == nil {
				return nil, errAgyInventory
			}
			ids[c.ID] = false
			names[c.Name] = true
			id := c.Box
			if id == "" {
				id = c.Stack
			}
			if c.Pod != "" {
				if !containerID.MatchString(c.Pod) || pods[c.Pod] != id {
					return nil, errAgyInventory
				}
			}
			g := boxes[id]
			if id != "" && g == nil {
				return nil, errAgyInventory
			}
			if g != nil {
				switch {
				case c.Box != "":
					if c.Stack != "" || c.Name != string(id) || c.Infra {
						return nil, errAgyInventory
					}
					g.main = true
				case c.Infra:
					if c.Pod == "" || c.Name != box.PodName(id)+"-infra" {
						return nil, errAgyInventory
					}
					g.infra = true
				default:
					if c.Pod == "" || !strings.HasPrefix(c.Name, box.SidecarName(id, "")) {
						return nil, errAgyInventory
					}
				}
				if (g.pod != "" || g.main && c.Box == "") && g.pod != c.Pod {
					return nil, errAgyInventory
				}
				g.pod = c.Pod
				stopped := c.Status == "exited" || c.Status == "stopped" || c.Status == "created" || c.Status == "configured"
				inert := c.Restart == "" || c.Restart == "no" || c.Restart == "none"
				g.active = g.active || !stopped || !inert || c.PID != 0
				g.metadata.Write(line)
			}
			if !checkAgyMounts(c, g, volumes, root, volumeRoot) {
				return nil, errAgyInventory
			}
		}
	}
	for _, missing := range ids {
		if missing {
			return nil, errAgyInventory
		}
	}
	for pod, id := range pods {
		if g := boxes[id]; g == nil || g.pod != pod || !g.infra {
			return nil, errAgyInventory
		}
	}
	var retained []box.RetainedNamespace
	for _, g := range boxes {
		if !g.legacy {
			continue
		}
		if g.active {
			return nil, errors.New("a legacy agy namespace has an active or restartable consumer")
		}
		if g.pod != "" && !g.main {
			return nil, errAgyInventory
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
			g.legacy = true
		}
	}
	return c.Box == "" || main
}

func overlaps(a, b string) bool {
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
