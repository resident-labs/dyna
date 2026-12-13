package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// agyStore is a store with ready hosts.
func agyStore(t *testing.T, hosts ...contract.HostName) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, name := range hosts {
		if err := s.AddHost(t.Context(), box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// clean inspects every open registration of the snapshot and finds each verified.
func clean(_ context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
	var out []AgyHostEvidence
	for _, r := range snapshot.Open() {
		out = append(out, AgyHostEvidence{Registration: r.ID, Host: r.Host, Verified: true})
	}
	return out, nil
}

// The cutover begins once and for good: it governs Antigravity with a held row that serves nothing, moving the revision so
// any admission read before it is stale; beginning it again inspects and changes nothing.
func TestBeginAgyCutoverHoldsAntigravity(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	before, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.BeginAgyCutover(ctx, clean, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row, governed := after.Providers[contract.ProviderAgy]
	if !governed || row.State != contract.ProviderHeld || row.Account != "" || after.Revision == before.Revision {
		t.Fatalf("after the cutover began: %+v, revision %d to %d", row, before.Revision, after.Revision)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error { return s.CheckAdmission(ctx, tx, Admission{Revision: before.Revision}) }); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("an admission read before the cutover: %v", err)
	}
	again, err := s.BeginAgyCutover(ctx, func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
		t.Fatal("a begun cutover was inspected again before it began")
		return nil, nil
	}, time.UnixMilli(2))
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatalf("a second begin started another cutover: %+v then %+v", first, again)
	}
	if now, err := s.ProviderActivations(ctx); err != nil || now.Revision != after.Revision {
		t.Fatalf("a second begin moved the revision: %d to %d, %v", after.Revision, now.Revision, err)
	}
}

// Whatever leaves a legacy agy program possibly with access to a sign-in refuses the cutover before it begins, and the
// refusal changes nothing: no cutover, no hold, no new admission revision.
func TestBeginAgyCutoverRefusesBeforeAnyChange(t *testing.T) {
	type inspect = func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error)
	for _, c := range []struct {
		name    string
		bare    bool
		setup   func(t *testing.T, s *Store)
		inspect func(s *Store) inspect
		reason  string
	}{
		{name: "no hosts", bare: true, reason: "there is no host to inspect"},
		{name: "replaced before inspection", setup: func(t *testing.T, s *Store) {
			// A is added, removed before it was ever ready, and another machine is added under its name.
			removeHost(t, s, "one")
			if err := s.AddHost(t.Context(), box.Host{Name: "one", SSH: "ssh://clean", State: box.HostReady, EngineHost: new(bool)}); err != nil {
				t.Fatal(err)
			}
		}, reason: "registration 1 of host one ended"},
		{name: "moved to another machine", setup: func(t *testing.T, s *Store) {
			if err := s.Write(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE hosts SET ssh='ssh://elsewhere' WHERE name='one'")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}, reason: "registration 1 of host one ended"},
		{name: "provisioning", setup: func(t *testing.T, s *Store) {
			if _, err := s.StartPoolNode(t.Context(), Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host node is not ready"},
		{name: "engine host", setup: func(t *testing.T, s *Store) {
			if err := s.SetEngineHost(t.Context(), "one", true); err != nil {
				t.Fatal(err)
			}
		}, reason: "host one is the engine's own host"},
		{name: "engine host unknown", setup: func(t *testing.T, s *Store) {
			if err := s.AddHost(t.Context(), box.Host{Name: "two", SSH: "ssh://two", State: box.HostReady}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host two is the engine's own host, or not known not to be"},
		{name: "draining", setup: func(t *testing.T, s *Store) {
			if err := s.Write(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE hosts SET state='draining' WHERE name='one'")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host one is not ready"},
		{name: "unverified", inspect: func(*Store) inspect {
			return func(_ context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				return []AgyHostEvidence{{Registration: snapshot.Open()[0].ID, Host: "one", Detail: "legacy agy state on a box volume"}}, nil
			}
		}, reason: "legacy agy state on a box volume"},
		{name: "missing", inspect: func(*Store) inspect {
			return func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error) { return nil, nil }
		}, reason: "was not inspected"},
		{name: "twice", inspect: func(*Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				out, _ := clean(ctx, snapshot)
				return append(out, out...), nil
			}
		}, reason: "reported twice"},
		{name: "not open", inspect: func(*Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				out, _ := clean(ctx, snapshot)
				return append(out, AgyHostEvidence{Registration: 99, Host: "ghost", Verified: true}), nil
			}
		}, reason: "is not open"},
		{name: "inspection failed", inspect: func(*Store) inspect {
			return func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				return nil, errors.New("host unreachable")
			}
		}, reason: "host unreachable"},
		{name: "host added during inspection", inspect: func(s *Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				if err := s.AddHost(ctx, box.Host{Name: "two", SSH: "ssh://two", State: box.HostReady, EngineHost: new(bool)}); err != nil {
					return nil, err
				}
				return clean(ctx, snapshot)
			}
		}, reason: "hosts changed during the inspection"},
		{name: "host removed during inspection", inspect: func(s *Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				if err := s.RemoveHost(ctx, "one"); err != nil {
					return nil, err
				}
				return clean(ctx, snapshot)
			}
		}, reason: "registration 1 of host one ended"},
		{name: "box launched during inspection", inspect: func(s *Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				_, release, err := s.BoxCutover(ctx)
				if err != nil {
					return nil, err
				}
				release()
				return clean(ctx, snapshot)
			}
		}, reason: "a box started during the inspection"},
		{name: "box launching", setup: func(t *testing.T, s *Store) {
			_, release, err := s.BoxCutover(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}, reason: "a box is starting"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one")
			if c.bare {
				s = agyStore(t)
			}
			if c.setup != nil {
				c.setup(t, s)
			}
			inspect := clean
			if c.inspect != nil {
				inspect = c.inspect(s)
			}
			before, err := s.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.BeginAgyCutover(ctx, inspect, time.UnixMilli(1))
			if !errors.Is(err, ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("begin: %v, want a refusal naming %q", err, c.reason)
			}
			if _, begun, err := s.AgyCutover(ctx); err != nil || begun {
				t.Fatalf("a refused cutover began: %v, %v", begun, err)
			}
			after, err := s.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, held := after.Providers[contract.ProviderAgy]; held || after.Revision != before.Revision {
				t.Fatalf("a refused cutover held Antigravity: %+v, revision %d to %d", after.Providers, before.Revision, after.Revision)
			}
		})
	}
}

func removeHost(t *testing.T, s *Store, name contract.HostName) {
	t.Helper()
	if err := s.RemoveHost(t.Context(), name); err != nil {
		t.Fatal(err)
	}
}

// The ledger opens a registration for each host added and each move to another machine, and closes it on removal or that
// move; provisioning a pool node fills in its address without closing anything. Rows are never removed, so the revision
// only grows.
func TestHostRegistrations(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	if _, err := s.StartPoolNode(ctx, Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishPoolNode(ctx, box.Host{Name: "node", SSH: "ssh://node", Pool: "p", CheckedAt: time.UnixMilli(1)}); err != nil {
		t.Fatal(err)
	}
	removeHost(t, s, "one")
	if err := s.AddHost(ctx, box.Host{Name: "one", SSH: "ssh://one", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []HostRegistration{
		{ID: 1, Host: "one", SSH: "ssh://one", Origin: "live", Closed: true},
		{ID: 2, Host: "node", SSH: "ssh://node", Origin: "live"},
		{ID: 3, Host: "one", SSH: "ssh://one", Origin: "live"},
	}
	if !slices.Equal(got.Registrations, want) || got.Revision != 4 {
		t.Fatalf("ledger: %+v", got)
	}
	if open := got.Open(); len(open) != 2 || open[0].ID != 2 || open[1].ID != 3 {
		t.Fatalf("open registrations: %+v", open)
	}
}

// The verification after the drain records the cutover verified only on exactly one verified entry for each open
// registration, read on the ledger's current revision, while nothing has closed a registration since.
func TestRecordAgyEvidence(t *testing.T) {
	for _, c := range []struct {
		name    string
		change  func(t *testing.T, s *Store)
		inspect func(HostRegistrationSnapshot) []AgyHostEvidence
		problem string
	}{
		{name: "verified"},
		{name: "missing", inspect: func(snapshot HostRegistrationSnapshot) []AgyHostEvidence {
			out, _ := clean(t.Context(), snapshot)
			return out[:1]
		}, problem: "host two (registration 2) was not inspected"},
		{name: "unverified", inspect: func(snapshot HostRegistrationSnapshot) []AgyHostEvidence {
			out, _ := clean(t.Context(), snapshot)
			out[1].Verified, out[1].Detail = false, "host connection unavailable"
			return out
		}, problem: "host two (registration 2): host connection unavailable"},
		{name: "twice", inspect: func(snapshot HostRegistrationSnapshot) []AgyHostEvidence {
			out, _ := clean(t.Context(), snapshot)
			return append(out, out[0])
		}, problem: "reported twice"},
		{name: "added since the snapshot", change: func(t *testing.T, s *Store) {
			if err := s.AddHost(t.Context(), box.Host{Name: "three", SSH: "ssh://three", State: box.HostReady, EngineHost: new(bool)}); err != nil {
				t.Fatal(err)
			}
		}, problem: "hosts changed during the verification"},
		// No engine path closes a registration while the cutover is unverified; the recheck holds even so.
		{name: "moved since the begin", change: func(t *testing.T, s *Store) {
			if _, err := s.writer.Exec("UPDATE hosts SET ssh='ssh://elsewhere' WHERE name='two'"); err != nil {
				t.Fatal(err)
			}
		}, problem: "registration 2 of host two ended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one", "two")
			cutover, err := s.BeginAgyCutover(ctx, clean, time.UnixMilli(1))
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.HostRegistrations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			evidence, _ := clean(ctx, snapshot)
			if c.inspect != nil {
				evidence = c.inspect(snapshot)
			}
			if c.change != nil {
				c.change(t, s)
			}
			problems, err := s.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, time.UnixMilli(2))
			if err != nil {
				t.Fatal(err)
			}
			held, _, err := s.AgyCutover(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if c.problem == "" {
				if len(problems) > 0 || !held.Verified {
					t.Fatalf("full evidence did not verify the cutover: %v, %+v", problems, held)
				}
				return
			}
			if held.Verified || !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.problem) }) {
				t.Fatalf("problems %q, verified %v; want %q", problems, held.Verified, c.problem)
			}
		})
	}
}

// A store upgraded to the host ledger has no record of the hosts it had before: the cutover never begins on it, however
// clean every host it knows is, and the preview says so too.
func TestPreLedgerStoreNeverBegins(t *testing.T) {
	dir := floorStore(t, func(db *sql.DB) {
		if _, err := db.Exec("INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('one','ssh://one','ready',1,1,1,1)"); err != nil {
			t.Fatal(err)
		}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	got, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []HostRegistration{{ID: 1, Host: "one", SSH: "ssh://one", Origin: "seeded"}}; !slices.Equal(got.Registrations, want) {
		t.Fatalf("seeded ledger: %+v", got)
	}
	if err := s.AgyCutoverPossible(ctx); !errors.Is(err, ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), "reconciliation") {
		t.Fatalf("preview on a pre-ledger store: %v", err)
	}
	if _, err := s.BeginAgyCutover(ctx, clean, time.UnixMilli(1)); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatalf("a pre-ledger store began the cutover: %v", err)
	}
	if _, begun, err := s.AgyCutover(ctx); err != nil || begun {
		t.Fatalf("a refused cutover began: %v, %v", begun, err)
	}
}
