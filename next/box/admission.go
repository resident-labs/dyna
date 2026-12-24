package box

import (
	"fmt"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
)

type PendingReason string

const (
	PendingCreateRetry    PendingReason = "create-retry"
	PendingOtherHostRetry PendingReason = "other-host-create-retry"
	PendingNoReadyHost    PendingReason = "no-ready-host"
	PendingCPU            PendingReason = "cpu"
	PendingMemory         PendingReason = "memory"
	PendingDisk           PendingReason = "disk"
	PendingRoomHost       PendingReason = "room-host"
	PendingRoomLimit      PendingReason = "room-limit"
	PendingInvalidSize    PendingReason = "invalid-size"
	// A room's pool brings its next node, so its boxes wait for that rather than for a host.
	PendingPoolNode   PendingReason = "pool-node"
	PendingPoolFailed PendingReason = "pool-failed"
	// PendingGPU says every card on the ready hosts is taken, up to its reserve, and PendingNoGPU that no ready host has one.
	PendingGPU   PendingReason = "gpu"
	PendingNoGPU PendingReason = "no-gpu"
	// PendingNoAgy says no ready host has agy installed and signed in, for a box of an agy session.
	PendingNoAgy PendingReason = "no-agy"
)

type Placement struct {
	Host   contract.HostName
	Reason PendingReason
	// Card is the GPU assigned on Host to a box that asked for one.
	Card int
}

func SliceName(id contract.BoxID) (string, error) {
	if id == "" {
		return "", fmt.Errorf("empty box ID")
	}
	return "dyna-" + string(id) + ".slice", nil
}

// DiskFloor is the free space a host keeps: a tenth of its disk, at least 20 GiB and at most 40 GiB. What fills a host is a
// box or a build, not a share of its size, so a big disk keeps no more than a small one needs.
func DiskFloor(total int64) int64 { return max(20*GiB, min(total/10, 40*GiB)) }

// DiskLow is the shared rule for host disk notices and status. Admission also accounts for a box's request;
// a host may refuse that request above the floor without being low on disk.
func DiskLow(free, floor int64) bool { return free < floor }

// Serves says whether a host takes new session boxes for a room.
func (h Host) Serves(room contract.RoomID) bool {
	return !h.NoAgents && h.servesRoom(room)
}

// AgentsOffFor reports whether the agents switch blocks this box. A pin alone is not a placement;
// admission assigns a slice before create, and the slice stays with the allocation if the container is removed.
func (h Host) AgentsOffFor(b *Box) bool {
	return h.NoAgents && (b == nil || b.Host != h.Name || b.Image == "" && b.Slice == "")
}

func (h Host) servesRoom(room contract.RoomID) bool {
	// A shared pool node lists the rooms that named its pool when it came up, but a room with no rule may use it too, so
	// takes holds each room to its rule and the list does not.
	shared := h.Pool != "" && h.Box == ""
	return shared || len(h.Rooms) == 0 || slices.Contains(h.Rooms, room)
}

// RunnerImage marks a CI runner where admission sees it as a box: one on a host, or one that waits for a host.
const RunnerImage = "runner"

// RunnerHosts are the hosts that take CI runners: ready, with ci on. The agents switch and the room list are for session
// boxes, so a runner ignores them, and Admit still holds it to its room's rule, as it does the room's boxes.
func RunnerHosts(hosts []Host) []Host {
	var open []Host
	for _, h := range hosts {
		if h.State == HostReady && h.Health != contract.HostDegraded && h.CI && !h.ExecOnly {
			h.Rooms, h.NoAgents = nil, false
			open = append(open, h)
		}
	}
	return open
}

// takes says whether a host may take a new box. A per-session node serves its one box, a shared node the rooms that name its
// pool or has no rule, and any other host every room whose rule, if it has one, names it.
func takes(h Host, id contract.BoxID, only []string) bool {
	switch {
	case h.Box != "":
		return h.Box == id
	case h.Pool != "":
		return len(only) == 0 || slices.Contains(only, h.Pool)
	}
	return len(only) == 0 || slices.Contains(only, string(h.Name))
}

// Admit uses snapshots of hosts and existing allocations. only is the room's rule: the hosts and the pool its new boxes may use,
// and none means any host.
func Admit(hosts []Host, boxes []Box, request Box, only ...string) Placement {
	if diskRequest(request.Size.Name) == 0 {
		return Placement{Reason: PendingInvalidSize}
	}
	var existing *Box
	for i := range boxes {
		if boxes[i].ID == request.ID && boxes[i].Host != "" {
			existing = &boxes[i]
			break
		}
	}
	// A pin with no slice or image is still a new allocation. It must also
	// satisfy room rules that changed while waiting for capacity.
	unplaced := existing == nil || existing.Image == "" && existing.Slice == ""
	reason := PendingNoReadyHost
	var chosen contract.HostName
	var best float64
	var card int
	for _, h := range hosts {
		// A create quarantine blocks new boxes, including retries, not wakes or CI runners.
		if h.State != HostReady || h.ExecOnly || h.Health == contract.HostDegraded && (existing == nil || existing.Image == "") || (existing != nil && h.Name != existing.Host) || (h.Problem != "" && request.Image != RunnerImage && (existing == nil || existing.State == contract.BoxPending && existing.Image == "")) {
			continue
		}
		if !h.servesRoom(request.Room) || h.AgentsOffFor(existing) || unplaced && !takes(h, request.ID, only) {
			if reason == PendingNoReadyHost {
				reason = PendingRoomHost
			}
			continue
		}
		if request.Agy && existing == nil && !h.Agy {
			if reason == PendingNoReadyHost {
				reason = PendingNoAgy
			}
			continue
		}
		// A card takes a request while its memory, less a tenth in reserve and the requests of the boxes holding it, covers it. A box
		// whose container exists keeps the card that container was made for.
		hostCard := 0
		if request.GPU > 0 {
			if len(h.GPUs) == 0 {
				if reason == PendingNoReadyHost {
					reason = PendingNoGPU
				}
				continue
			}
			hostCard = -1
			for _, g := range h.GPUs {
				if existing != nil && existing.Image != "" && g.Index != existing.GPUCard {
					continue
				}
				left := GPUUsable(g)
				for _, b := range boxes {
					if b.Host == h.Name && b.ID != request.ID && b.GPUCard == g.Index && b.HoldsGPU() {
						left -= int64(b.GPU) * GiB
					}
				}
				if left >= int64(request.GPU)*GiB {
					hostCard = g.Index
					break
				}
			}
			if hostCard < 0 {
				reason = PendingGPU
				continue
			}
		}
		if h.MemUsed >= h.MemBytes-h.MemBytes/5 {
			reason = PendingMemory
			continue
		}
		load := Reservations(h, boxes, request)
		cpu, runnerCPU, mem, disk := load.CPU, load.RunnerCPU, load.Memory, load.DiskFree
		cpuBudget := load.CPUBudget
		if int64(load.HeldCPU+request.Size.CPUs)*1000 > load.CPUCap || request.Image == RunnerImage && int64(runnerCPU+request.Size.CPUs)*1000 > load.RunnerCPUCap {
			reason = PendingCPU
			continue
		}
		// A box whose container is here can wake on a host it alone outgrows, since it can go nowhere else; the measured backstop
		// above still holds. Any other session box larger than the host's memory after services waits, whatever the scale allows; runners keep to their
		// CI scale.
		alone := existing != nil && existing.Image != "" && load.HeldMemory == 0
		if !alone && (load.HeldMemory+request.Size.MemBytes > load.MemoryCap || request.Image != RunnerImage && request.Size.MemBytes > load.MemoryBudget) || request.Image == RunnerImage && load.RunnerMemory+request.Size.MemBytes > load.RunnerMemoryCap {
			reason = PendingMemory
			continue
		}
		disk -= load.DiskNeeded
		if disk < h.DiskFloor {
			reason = PendingDisk
			continue
		}
		// Earlier capacity guards reject hosts with zero CPUs or memory.
		cpuFree := float64(4*cpuBudget-int64(cpu+request.Size.CPUs)*1000) / float64(4*cpuBudget)
		memFree := float64(load.MemoryCap-mem-request.Size.MemBytes) / float64(load.MemoryCap)
		headroom := min(cpuFree, memFree)
		if request.Image == RunnerImage {
			// A share of the host, not a count of cores, so a big host fills in step with the small ones, not ahead of them.
			headroom = (runnerIdleCores(h, runnerCPU) - float64(request.Size.CPUs)) / float64(h.CPUs)
		}
		if chosen == "" || headroom > best || (headroom == best && h.Name < chosen) {
			chosen, best, card = h.Name, headroom, hostCard
		}
	}
	if chosen == "" {
		return Placement{Reason: reason}
	}
	return Placement{Host: chosen, Card: card}
}

// GPUUsable is the VRAM of a card that boxes may ask for: its memory less a tenth kept in reserve for the host's own use.
func GPUUsable(g contract.GPU) int64 { return g.MemBytes - g.MemBytes/10 }

// runnerIdleCores accounts for runners started since the heartbeat, before they use CPU: each is counted at half its CPUs,
// which is what a runner uses on average, so a host is not held to one runner per reserved core set.
// A host with no measurement yet is ranked on its runners alone, on the same scale as the others.
func runnerIdleCores(h Host, runnerCPU int) float64 {
	used := float64(runnerCPU) / 2
	if h.CPUUsed != nil {
		used = max(used, *h.CPUUsed)
	}
	return float64(h.CPUs) - used
}

// AdmitRunner prefers image-ready hosts with enough real idle cores, then other idle
// hosts. If none admits the runner, the busiest fleet still spreads by idle share, image-ready hosts first.
func AdmitRunner(hosts, ready []Host, boxes []Box, request Box, only ...string) Placement {
	idle := func(hosts []Host) []Host {
		return slices.DeleteFunc(slices.Clone(hosts), func(h Host) bool {
			if h.CPUUsed == nil {
				return true
			}
			_, runnerCPU, _, _, _ := hostLoad(h, boxes, request.ID)
			return runnerIdleCores(h, runnerCPU) < float64(request.Size.CPUs)
		})
	}
	for _, candidates := range [][]Host{idle(ready), idle(hosts)} {
		if p := Admit(candidates, boxes, request, only...); p.Host != "" {
			return p
		}
	}
	var placement Placement
	for _, candidates := range [][]Host{ready, hosts} {
		placement = Admit(candidates, boxes, request, only...)
		if placement.Host != "" {
			return placement
		}
	}
	return placement
}

// LocalMemory returns the total and used bytes from the text of /proc/meminfo.
func LocalMemory(meminfo string) (total, used int64) {
	var avail int64
	for _, line := range strings.Split(meminfo, "\n") {
		fmt.Sscanf(line, "MemTotal: %d", &total)
		fmt.Sscanf(line, "MemAvailable: %d", &avail)
	}
	return total * 1024, (total - avail) * 1024
}
