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

// Leave a quarter of the actual task limit for thread growth, link
// reconnects, probes and retirement. Only a new process needs admission.
func (m *manager) atCapacity() bool {
	if m.slots != nil && len(m.slots) == cap(m.slots) {
		return true
	}
	limit, err := cgroupValue(m.cgroup, "pids.max")
	if err != nil {
		return true
	}
	used, err := cgroupValue(m.cgroup, "pids.current")
	return err != nil || used >= limit/4*3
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
