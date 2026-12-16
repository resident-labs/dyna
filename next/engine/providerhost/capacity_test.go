package providerhost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
)

func TestPiGLaunchAlongsideLegacyReservations(t *testing.T) {
	s, a := fixture(t)
	// Four 4 GiB peers and three 1 GiB peers remain after the old runtime stops.
	for i, gib := range []int{4, 4, 4, 4, 1, 1, 1} {
		if err := os.WriteFile(filepath.Join(s.Layout.Data, fmt.Sprintf("peer%d.limit", i)), []byte(fmt.Sprint(gib<<30)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	calls := logCalls(t)
	if strings.Count(calls, "provider-runtime pig 2") != 1 || strings.Contains(calls, "rm --force") {
		t.Fatal(calls)
	}
	if _, err := s.budget(t.Context(), "another", noSmoke); !errors.Is(err, ErrCapacity) {
		t.Fatalf("overcommitted host: %v", err)
	}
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
	write(s.meminfo, "MemTotal: 32006052 kB\nMemAvailable: 6100000 kB\n")
	if b, err := s.budget(ctx, "p", noSmoke); err != nil || b != provider.PiG {
		t.Fatalf("expected PiG only: %v, %v", b, err)
	}
	for _, p := range []contract.AccountProvider{contract.ProviderAgy, contract.ProviderVibe} {
		if _, err := s.budget(ctx, p, noSmoke); !errors.Is(err, ErrCapacity) {
			t.Fatalf("undersized ACP %s: %v", p, err)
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
