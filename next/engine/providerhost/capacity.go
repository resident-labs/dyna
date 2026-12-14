package providerhost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
)

var errBudget = errors.New("could not verify provider memory reservations")

// Called under the cross-process start lock. Count the hard ceilings even
// for idle, stopped and older containers. Never count swap or assume low
// current usage will last. A concurrent removal can only free more room.
func (s *Supervisor) budget(ctx context.Context, p contract.AccountProvider, smoke smokeMode) (provider.Budget, error) {
	path := s.meminfo
	if path == "" {
		path = "/proc/meminfo"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, errBudget
	}
	total, used := podman.LocalMemory(string(data))
	if total <= 0 || used < 0 || used > total {
		return 0, errBudget
	}
	// Leave a third of physical RAM to the engine and other services.
	// Also refuse a boot that would take available RAM below ten percent.
	remaining := total - total/3
	out, err := exec.CommandContext(ctx, "podman", "ps", "--all", "--filter", "label="+activationLabel, "--quiet", "--no-trunc").Output()
	if err != nil {
		return 0, errBudget
	}
	if ids := strings.Fields(string(out)); len(ids) != 0 {
		args := []string{"container", "inspect", "--format", "{{.ID}} {{.HostConfig.Memory}}", "--"}
		out, err := exec.CommandContext(ctx, "podman", append(args, ids...)...).Output()
		if err != nil {
			return 0, errBudget
		}
		missing := make(map[string]bool, len(ids))
		for _, id := range ids {
			missing[id] = true
		}
		for line := range strings.Lines(string(out)) {
			id, raw, _ := strings.Cut(strings.TrimSpace(line), " ")
			limit, err := strconv.ParseInt(raw, 10, 64)
			if !missing[id] || err != nil || limit <= 0 {
				return 0, errBudget
			}
			delete(missing, id)
			if limit > remaining {
				return 0, ErrCapacity
			}
			remaining -= limit
		}
		if len(missing) != 0 {
			return 0, errBudget
		}
	}
	room := min(remaining, total-used-total/10)
	if room < int64(provider.Compact)*box.GiB {
		return 0, ErrCapacity
	}
	if smoke == noSmoke && p != contract.ProviderAgy && p != contract.ProviderVibe {
		// A small PiG runtime can be replaced even when its old
		// reservation is the only space left. ACP never scales down.
		if room < int64(provider.Full)*box.GiB {
			return provider.Compact, nil
		}
		if s.ProviderDemand != nil {
			demand, err := s.ProviderDemand(ctx, p)
			if err != nil {
				return 0, errBudget
			}
			if demand <= provider.Compact.Workers() {
				return provider.Compact, nil
			}
		}
	}
	if room < int64(provider.Full)*box.GiB {
		return 0, ErrCapacity
	}
	return provider.Full, nil
}
