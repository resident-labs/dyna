package provider

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A rootless Podman installation without cgroup delegation can warn and ignore
// requested limits. Don't certify such a runtime against the shared budget.
func checkLimits(root string) error {
	for name, limit := range map[string]uint64{"memory.max": 4 << 30, "memory.swap.max": 0, "pids.max": 1024} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		actual, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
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
	if qErr != nil || pErr != nil || window == 0 || micros > 4*window {
		return errors.New("provider CPU limit not enforced")
	}
	return nil
}
