package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

// The store can outlive any one engine process. Simulate loss between a
// successful host action and the write that acknowledges it.
type upgradeHost struct {
	t       *testing.T
	live    map[contract.AccountProvider]private.Activation
	cut     string
	actions int
}

var errUpgradeInterrupted = errors.New("interrupted")

func (h *upgradeHost) CheckScratch() error {
	h.actions++
	if h.cut == "scratch" || h.cut == "recovery scratch" {
		return errUpgradeInterrupted
	}
	return nil
}
func (h *upgradeHost) StopPublished(ctx context.Context, a private.Activation) error {
	return h.Stop(ctx, a)
}
func (h *upgradeHost) Stop(_ context.Context, a private.Activation) error {
	h.actions++
	if live, ok := h.live[a.Provider]; ok && live != a {
		h.t.Fatalf("stopped %v instead of %v", a, live)
	}
	delete(h.live, a.Provider)
	if h.cut == "stop" || (h.cut == "published" && a.Provider == contract.ProviderOpenAI) {
		h.cut = ""
		return errUpgradeInterrupted
	}
	return nil
}
func (h *upgradeHost) Start(_ context.Context, a private.Activation) error {
	h.actions++
	if live, ok := h.live[a.Provider]; ok {
		h.t.Fatalf("started %v beside %v", a, live)
	}
	h.live[a.Provider] = a
	if h.cut == "launch" {
		h.cut = ""
		return errUpgradeInterrupted
	}
	return nil
}
func (h *upgradeHost) ProbePublished(_ context.Context, a private.Activation) error {
	h.actions++
	if h.cut == "probe" {
		return errUpgradeInterrupted
	}
	if h.live[a.Provider] != a {
		return providerhost.ErrRuntimeLost
	}
	return nil
}

func TestRuntimeUpgradeRecoversAndRepeats(t *testing.T) {
	ctx, l := t.Context(), box.Layout{Data: t.TempDir()}
	st, err := store.Open(l.Data)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	host := &upgradeHost{t: t, live: map[contract.AccountProvider]private.Activation{}}
	for _, p := range []contract.AccountProvider{contract.ProviderOpenAI, contract.ProviderAgy, contract.ProviderVibe} {
		host.live[p] = storetest.Activate(t, st, p, contract.AccountID(p))
	}
	for major := 1; major <= 2; major++ {
		if _, err := st.RecordEngineStart(ctx, "source", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckRuntimeMajor(ctx, l, major); err == nil {
			t.Fatal("ordinary deploy accepted older pins")
		}
		p, err := store.PreviewRuntimeUpgrade(ctx, l.Data, major)
		if err != nil {
			t.Fatal(err)
		}
		var ticket store.RuntimeTicket
		if major == 1 {
			ticket, err = p.BootstrapTicket("target")
		} else {
			p.Ticket.Artifact = "target"
			ticket, err = st.FenceRuntimePreview(ctx, p.Ticket)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PrepareRuntimeUpgrade(ctx, l, ticket, CompactRuntime); err == nil {
			t.Fatal("prepared while engine open")
		}
		if err := st.RecordEngineStop(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if err := store.PrepareRuntimeUpgrade(ctx, l, ticket, CompactRuntime); err != nil {
			t.Fatal(err)
		}
		for _, cut := range []string{"scratch", "stop", "launch", "recovery scratch", "published", "stop", "probe", ""} {
			st, err = store.OpenForEngine(ctx, l.Data, major, "target")
			if err != nil {
				t.Fatal(err)
			}
			host.cut = cut
			err = UpgradeRuntimes(ctx, st, host, major, "target")
			if cut == "" {
				if err != nil {
					t.Fatal(err)
				}
				break
			}
			if !errors.Is(err, errUpgradeInterrupted) {
				t.Fatalf("%s: %v", cut, err)
			}
			if cut == "scratch" {
				snapshot, err := st.ProviderActivations(ctx)
				if err != nil || snapshot.Revision != ticket.Revision || len(host.live) != 3 {
					t.Fatalf("scratch refusal disturbed old pins: %v %v", snapshot, err)
				}
			}
			if cut == "recovery scratch" && len(host.live) != 2 {
				t.Fatal("scratch pressure blocked cleanup of an uncertain successor or allowed a new launch")
			}
			if err := st.VerifyRuntimeUpgrade(ctx, ticket); err == nil {
				t.Fatalf("%s: partial replacement was verified", cut)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			if cut == "published" {
				delete(host.live, contract.ProviderAgy)
			}
			if wrong, err := store.OpenForEngine(ctx, l.Data, major, "other"); err == nil {
				wrong.Close()
				t.Fatal("accepted a different build after commitment")
			}
		}
		snapshot, err := st.ProviderActivations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Providers) != 3 {
			t.Fatal(snapshot)
		}
		for p, row := range snapshot.Providers {
			if row.Account != contract.AccountID(p) || host.live[p] != row.Activation {
				t.Fatal(row)
			}
		}
		// A request admitted immediately after startup can switch accounts
		// before the first deploy command gets its owner socket response.
		host.live[contract.ProviderOpenAI] = storetest.Activate(t, st, contract.ProviderOpenAI, "quota-switch")
		if err := st.VerifyRuntimeUpgrade(ctx, ticket); err != nil {
			t.Fatalf("first verify after opening admission: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		st, err = store.OpenForEngine(ctx, l.Data, major, "patch")
		if err != nil {
			t.Fatal(err)
		}
		before := host.actions
		if err := UpgradeRuntimes(ctx, st, host, major, "patch"); err != nil || before != host.actions {
			t.Fatalf("ordinary restart touched pins: %v", err)
		}
		if err := store.CheckRuntimeMajor(ctx, l, major); err != nil {
			t.Fatal(err)
		}
		if major == 1 {
			// The next native fence needs a room available for box smoke.
			if err := st.CreateRoom(ctx, "smoke", "smoke", time.Now()); err != nil {
				t.Fatal(err)
			}
			host.live[contract.ProviderOpenAI] = storetest.Activate(t, st, contract.ProviderOpenAI, contract.AccountID(contract.ProviderOpenAI))
		} else {
			if err := st.VerifyRuntimeUpgrade(ctx, ticket); err != nil {
				t.Fatalf("could not finish after a later quota switch: %v", err)
			}
			ticket.ID = "stale"
			if err := st.VerifyRuntimeUpgrade(ctx, ticket); err == nil {
				t.Fatal("accepted another deployment's ticket")
			}
		}

	}
}
