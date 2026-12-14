package providerhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestIdleRefreshFreesCapacityWithoutMovingPeers(t *testing.T) {
	s, agy := proofFixture(t)
	ctx := t.Context()
	// Start with five old full-size containers on a 30.5 GiB host.
	start := func(a private.Activation) {
		t.Helper()
		if err := s.Start(ctx, a); err != nil {
			t.Fatalf("start %s: %v", a.Provider, err)
		}
	}
	start(agy)
	busy := private.Activation{Provider: "busy", Account: "busy-a", Generation: 12}
	start(busy)
	for _, p := range []contract.AccountProvider{"old-a", "old-b"} {
		start(private.Activation{Provider: p, Account: "account", Generation: 13})
	}
	idle := private.Activation{Provider: "idle", Account: "idle-a", Generation: 14}
	start(idle)
	other := private.Activation{Provider: "custom-new", Account: "new-a", Generation: 15}
	if err := s.Start(ctx, other); !errors.Is(err, ErrCapacity) {
		t.Fatalf("unreserved sixth provider: %v", err)
	}
	s.ProviderDemand = func(_ context.Context, p contract.AccountProvider) (int, error) {
		if p == busy.Provider {
			return 9, nil
		}
		return 0, nil
	}
	replace := func(a private.Activation) private.Activation {
		t.Helper()
		if err := s.StopPublished(ctx, a); err != nil {
			t.Fatal(err)
		}
		a.Generation += 100
		start(a)
		return a
	}
	idle = replace(idle)
	start(other)
	for _, p := range []contract.AccountProvider{"new-b", "new-c"} {
		start(private.Activation{Provider: p, Account: "account", Generation: 16})
	}
	// 4 full plus 4 compact consumes 20 GiB. The other providers stayed up.
	commands := logCalls(t)
	if strings.Count(commands, "rm --force") != 1 || strings.Count(commands, "--memory=4g") != 5 {
		t.Fatal("moved or downsized another provider")
	}
	for _, flag := range []string{"--memory=1g", "--memory-swap=1g", "--pids-limit=256", "--cpus=1", "size=256m", "provider-runtime pig 1"} {
		if strings.Count(commands, flag) != 4 {
			t.Errorf("compact limits missing %s", flag)
		}
	}
	if err := s.Start(ctx, private.Activation{Provider: "extra", Account: "extra", Generation: 35}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("unreserved provider: %v", err)
	}
	start(idle)   // Verifying an existing receipt consumes no second reservation.
	replace(idle) // A compact replacement fits its own single GiB.
	replace(busy)
	_, lost, err := s.AgyProof(agy)
	if err != nil {
		t.Fatal(err)
	}
	// Recovery must drop the old proof and complete the new one at capacity.
	if err := s.Stop(ctx, agy); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lost:
	default:
		t.Fatal("old boot survived removal")
	}
	agy.Generation += 100
	start(agy)
	if _, _, err := s.AgyProof(agy); err != nil {
		t.Fatal(err)
	}
	if strings.Count(logCalls(t), "--memory=4g") != 7 {
		t.Fatal("busy PiG or AGY lost its full budget")
	}
	// There is no replacement count cap: another light runtime's
	// turnover makes room for a ninth provider on this same host.
	replace(private.Activation{Provider: "old-a", Account: "account", Generation: 13})
	start(private.Activation{Provider: "extra", Account: "extra", Generation: 36})
}

func TestBudgetRequiresCompleteReservationsAndAvailableRAM(t *testing.T) {
	s, a := fixture(t)
	ctx := t.Context()
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	id, _, err := lookup(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	limit := filepath.Join(s.Layout.Data, id+".limit")
	for _, v := range []string{"0", "-1", "not-a-number", ""} {
		write(limit, v)
		if _, err := s.budget(ctx, "p", noSmoke); !errors.Is(err, errBudget) {
			t.Errorf("accepted memory %q: %v", v, err)
		}
	}
	write(limit, "4294967296")
	write(s.meminfo, "MemTotal: 32006052 kB\nMemAvailable: 3700000 kB\nSwapFree: 32000000 kB\n")
	if _, err := s.budget(ctx, "p", noSmoke); !errors.Is(err, ErrCapacity) {
		t.Fatalf("ignored pressure: %v", err)
	}
	write(s.meminfo, "MemTotal: 32006052 kB\nMemAvailable: 5100000 kB\n")
	if b, err := s.budget(ctx, "p", noSmoke); err != nil || b != provider.Compact {
		t.Fatalf("expected compact only: %v, %v", b, err)
	}
	for _, p := range []contract.AccountProvider{contract.ProviderAgy, contract.ProviderVibe} {
		if _, err := s.budget(ctx, p, noSmoke); !errors.Is(err, ErrCapacity) {
			t.Fatalf("compact ACP %s: %v", p, err)
		}
	}
	if _, err := s.budget(ctx, "smoke", proofSmoke); !errors.Is(err, ErrCapacity) {
		t.Fatalf("unreserved smoke: %v", err)
	}
	write(filepath.Join(s.Layout.Data, "skip-budget"), "")
	if _, err := s.budget(ctx, "p", noSmoke); !errors.Is(err, errBudget) {
		t.Fatalf("partial inspect accepted: %v", err)
	}
}
