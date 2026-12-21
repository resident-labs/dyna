package provider

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Budget is the amount reserved at launch, in GiB.
type Budget int

const (
	WorkerSmoke Budget = 1 // synthetic worker only
	PiG         Budget = 2
	Standard    Budget = 4 // Vibe and ownership proof
	Agy         Budget = 8
)

func (b Budget) CPUs() int { return int(min(b, Standard)) }
func (b Budget) PIDs() int {
	// A PiG conversation runs both a Go worker and a Go link. Linux
	// counts every OS thread. 32 busy pairs already exceeded 512 tasks.
	if b == PiG {
		return 1024
	}
	return 256 * int(b)
}

func cgroupValue(root, name string) (uint64, error) {
	raw, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
}

// Keep a quarter of the actual task limit for thread growth, reconnects
// and retirement. PiG has no fixed worker count, so also leave a quarter
// of RAM for active workers to grow and for kernel overhead.
func (m *manager) capacityRefusal() string {
	if m.slots != nil && len(m.slots) == cap(m.slots) {
		return AtCapacity
	}
	limit, err := cgroupValue(m.cgroup, "pids.max")
	if err != nil {
		return TaskPressure
	}
	used, err := cgroupValue(m.cgroup, "pids.current")
	if err != nil || used >= limit/4*3 {
		return TaskPressure
	}
	if m.adapter != "pig" {
		return ""
	}
	limit, err = cgroupValue(m.cgroup, "memory.max")
	if err != nil {
		return MemoryPressure
	}
	// Count anonymous memory and tmpfs, as the host load check does.
	// A large scratch scan can fill the file cache even with no workers.
	stats, err := os.ReadFile(filepath.Join(m.cgroup, "memory.stat"))
	if err != nil {
		return MemoryPressure
	}
	remaining := limit / 4 * 3
	var fields int
	for line := range strings.Lines(string(stats)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "anon" && name != "shmem" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n >= remaining {
			return MemoryPressure
		}
		remaining -= n
		fields++
	}
	if fields != 2 {
		return MemoryPressure
	}
	return ""
}

// A rootless Podman installation without cgroup delegation can warn and ignore
// requested limits. Don't certify such a runtime against the shared budget.
func checkLimits(root string, budget Budget) error {
	for name, limit := range map[string]uint64{"memory.max": uint64(budget) << 30, "memory.swap.max": 0, "pids.max": uint64(budget.PIDs())} {
		actual, err := cgroupValue(root, name)
		if err != nil || actual > limit {
			return errors.New("provider limit not enforced: " + name)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "cpu.max"))
	if err != nil {
		return err
	}
	quota, period, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
	micros, qErr := strconv.ParseUint(quota, 10, 64)
	window, pErr := strconv.ParseUint(period, 10, 64)
	if qErr != nil || pErr != nil || window == 0 || micros > uint64(budget.CPUs())*window {
		return errors.New("provider CPU limit not enforced")
	}
	return nil
}
