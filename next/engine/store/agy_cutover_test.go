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
	"github.com/resident-labs/dyna/contract/private"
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

// begin plans the cutover on inspect and begins it.
func begin(ctx context.Context, s *Store, inspect func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error)) (AgyCutover, error) {
	plan, err := s.PlanAgyCutover(ctx, inspect)
	if err != nil {
		return AgyCutover{}, err
	}
	return s.BeginAgyCutover(ctx, plan, time.UnixMilli(1))
}

// The cutover begins once and for good: it governs Antigravity with a held row that serves nothing, moving the revision so
// any admission read before it is stale; beginning it again changes nothing.
func TestBeginAgyCutoverHoldsAntigravity(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	before, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanAgyCutover(ctx, clean)
	if err != nil {
		t.Fatal(err)
	}
	unlock := s.LockAdmission()
	_, err = s.BeginAgyCutover(ctx, plan, time.UnixMilli(1))
	unlock()
	if !errors.Is(err, ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), "placement") {
		t.Fatalf("cutover crossed allocation commit: %v", err)
	}
	first, err := s.BeginAgyCutover(ctx, plan, time.UnixMilli(1))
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
	again, err := s.BeginAgyCutover(ctx, plan, time.UnixMilli(2))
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
		{name: "provisioning", setup: func(t *testing.T, s *Store) {
			if _, err := s.StartPoolNode(t.Context(), Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host node is not ready"},
		{name: "duplicate engine hosts", setup: func(t *testing.T, s *Store) {
			if err := s.SetEngineHost(t.Context(), 1, true); err != nil {
				t.Fatal(err)
			}
			if err := s.AddHost(t.Context(), box.Host{Name: "two", SSH: "ssh://two", State: box.HostReady, EngineHost: new(true)}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host one has an unknown or conflicting engine identity"},
		{name: "engine host unknown", setup: func(t *testing.T, s *Store) {
			if err := s.AddHost(t.Context(), box.Host{Name: "two", SSH: "ssh://two", State: box.HostReady}); err != nil {
				t.Fatal(err)
			}
		}, reason: "host two has an unknown or conflicting engine identity"},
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
		{name: "wrong host", inspect: func(*Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				out, _ := clean(ctx, snapshot)
				out[0].Host = "other"
				return out, nil
			}
		}, reason: "is not open"},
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
		}, reason: "hosts changed during the inspection"},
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
		{name: "host operation during inspection", inspect: func(s *Store) inspect {
			return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
				_, release, err := s.AgyAdmission(ctx, "one", true)
				if err != nil {
					return nil, err
				}
				release()
				return clean(ctx, snapshot)
			}
		}, reason: "a box started during the inspection"},
		{name: "host operation under way", setup: func(t *testing.T, s *Store) {
			_, release, err := s.AgyAdmission(t.Context(), "one", true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}, reason: "a box is starting"},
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
			_, err = begin(ctx, s, inspect)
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
	if _, _, err := s.AgyAdmission(ctx, "node", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("admitted an incomplete registration: %v", err)
	}
	if err := s.FinishPoolNode(ctx, box.Host{Name: "node", SSH: "ssh://node", Pool: "p", CheckedAt: time.UnixMilli(1)}); err != nil {
		t.Fatal(err)
	}
	if a, _, err := s.AgyAdmission(ctx, "node", false); err != nil || a.Destination != "ssh://node" {
		t.Fatalf("completed registration: %+v, %v", a, err)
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
		before  bool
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
			if _, err := s.writer.Exec(`INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at,engine_host) VALUES('three','ssh://three','ready',0,0,0,0,0)`); err != nil {
				t.Fatal(err)
			}
		}, problem: "hosts changed during the verification"},
		// No engine path closes a registration while the cutover is unverified; the recheck holds even so.
		{name: "moved since the begin, before the snapshot", before: true, change: func(t *testing.T, s *Store) {
			if _, err := s.writer.Exec("UPDATE hosts SET ssh='ssh://elsewhere' WHERE name='two'"); err != nil {
				t.Fatal(err)
			}
		}, problem: "registration 2 of host two ended during the cutover"},
		{name: "moved since the begin", change: func(t *testing.T, s *Store) {
			if _, err := s.writer.Exec("UPDATE hosts SET ssh='ssh://elsewhere' WHERE name='two'"); err != nil {
				t.Fatal(err)
			}
		}, problem: "registration 2 of host two ended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one", "two")
			cutover, err := begin(ctx, s, clean)
			if err != nil {
				t.Fatal(err)
			}
			if c.before {
				c.change(t, s)
			}
			snapshot, err := s.HostRegistrations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			evidence, _ := clean(ctx, snapshot)
			if c.inspect != nil {
				evidence = c.inspect(snapshot)
			}
			if c.change != nil && !c.before {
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

// Hosts outside Dyna's reach never refuse the cutover and are never counted verified: a store upgraded to the ledger, and
// a host replaced under its name before it was ever inspected, begin with each recorded unproven.
func TestBeginAgyCutoverRecordsHostsOutsideReach(t *testing.T) {
	dir := floorStore(t, func(db *sql.DB) {
		if _, err := db.Exec("INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at,engine_host) VALUES('one','ssh://one','ready',1,1,1,1,0)"); err != nil {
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
	// One is removed before it was ever ready and another machine added under its name.
	removeHost(t, s, "one")
	if err := s.AddHost(ctx, box.Host{Name: "one", SSH: "ssh://clean", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgyCutoverPossible(ctx); err != nil {
		t.Fatalf("hosts outside reach refused the cutover: %v", err)
	}
	cutover, err := begin(ctx, s, clean)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		registration int64
		host         contract.HostName
		verified     bool
		detail       string
	}
	rows, err := queryAll(ctx, s.Read(), func(r scanner) (out row, err error) {
		err = r.Scan(&out.registration, &out.host, &out.verified, &out.detail)
		return
	}, "SELECT registration,host,verified,detail FROM agy_cutover_hosts WHERE cutover=? ORDER BY registration", cutover.ID)
	if want := []row{{0, "", false, agyOutsideReach}, {1, "one", false, agyOutsideReach}}; err != nil || !slices.Equal(rows, want) {
		t.Fatalf("hosts outside reach: %+v, %v", rows, err)
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	evidence, _ := clean(ctx, snapshot)
	if problems, err := s.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, time.UnixMilli(2)); err != nil || len(problems) > 0 {
		t.Fatalf("verification on today's hosts: %v, %v", problems, err)
	}
	if rows, err := queryAll(ctx, s.Read(), func(r scanner) (out row, err error) {
		err = r.Scan(&out.registration, &out.host, &out.verified, &out.detail)
		return
	}, "SELECT registration,host,verified,detail FROM agy_cutover_hosts WHERE cutover=? AND verified=1", cutover.ID); err != nil || len(rows) != 1 || rows[0].registration != 2 {
		t.Fatalf("verified hosts: %+v, %v", rows, err)
	}
}

// retaining inspects every open registration clean, with one host retaining the given namespaces.
func retaining(host contract.HostName, namespaces ...box.RetainedNamespace) func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
	return func(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
		out, _ := clean(ctx, snapshot)
		for i := range out {
			if out[i].Host == host {
				out[i].Retained = namespaces
			}
		}
		return out, nil
	}
}

// The cutover reserves a workspace holding legacy agy state only when nothing could need it again: not a session's current
// box, nor one still closing, owned by a record of its host, and not on a pool node. Otherwise it refuses with nothing
// changed.
func TestPlanAgyCutoverRefusesWorkspacesItCannotReserve(t *testing.T) {
	legacy := box.RetainedNamespace{Box: "b", Epoch: 2, Digest: "d"}
	for _, c := range []struct {
		name, setup, reason string
	}{
		{"current", `INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','one','','agent','stopped','','',1,1)`, "session s's workspace b on host one holds legacy agy state; move the session to a non-agy profile"},
		{"failed", `INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','one','','agent','failed','','',1,1)`, "session s's workspace b"},
		{"closing", `UPDATE sessions SET closed_at=1 WHERE id='s'; INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','one','','agent','stopped','','',1,1)`, "still being closed"},
		{"retried", `INSERT INTO room_leftovers(host,room,box,slice) VALUES('one','r','b','x'); INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','two','','agent','stopped','','',1,1)`, "session s's workspace b"},
		{"retried closing", `UPDATE sessions SET closed_at=1 WHERE id='s'; INSERT INTO room_leftovers(host,room,box,slice) VALUES('one','r','b','x'); INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','two','','agent','stopped','','',1,1)`, "still being closed"},
		{"unowned", ``, "no record of Dyna's owns it"},
		{"pool", `INSERT INTO room_leftovers(host,room,box,slice) VALUES('one','r','b','x'); UPDATE hosts SET pool='p' WHERE name='one'`, "could keep incurring charges"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one", "two")
			if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,1,1); INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','r','s','p','open','',1);` + c.setup); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PlanAgyCutover(ctx, retaining("one", legacy)); !errors.Is(err, ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("plan: %v, want %q", err, c.reason)
			}
		})
	}
}

// Begin reserves each legacy workspace for good, as it found it, in the same write as the hold: its cleanup debt goes, and
// no path touches it again. The verification after the drain needs exactly that set on each host, nothing new, missing
// or changed, and a host's admission carries it.
func TestBeginAgyCutoverReservesLegacyWorkspaces(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one", "two")
	if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,1,1); INSERT INTO sessions(id,room,name,profile,state,goal,created_at,closed_at) VALUES('s','r','s','p','closed','',1,2);
		INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','one','','agent','deleted','','slice-b',1,1);
		INSERT INTO room_leftovers(host,room,box,slice) VALUES('one','gone','c','slice-c')`); err != nil {
		t.Fatal(err)
	}
	b := box.RetainedNamespace{Box: "b", Epoch: 2, Digest: "db"}
	c := box.RetainedNamespace{Box: "c", Epoch: 5, Digest: "dc"}
	// A read on the host, such as a heartbeat or a long build, is under way throughout: it never holds the cutover up.
	if _, _, err := s.AgyAdmission(ctx, "one", false); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanAgyCutover(ctx, retaining("one", b, c))
	if err != nil {
		t.Fatal(err)
	}
	// A workspace that appears between the inspection and the begin refuses the begin.
	stale := plan
	stale.Evidence = slices.Clone(plan.Evidence)
	stale.Evidence[0].Retained = []box.RetainedNamespace{b}
	if _, err := s.BeginAgyCutover(ctx, stale, time.UnixMilli(1)); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatalf("begin on a changed plan: %v", err)
	}
	cutover, err := s.BeginAgyCutover(ctx, plan, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []contract.BoxID{"b", "c"} {
		if err := s.CheckBoxAccess(ctx, "one", id); !errors.Is(err, box.ErrRetained) {
			t.Fatalf("%s is not retained: %v", id, err)
		}
	}
	if debts, err := s.BoxLeftovers(ctx, "c"); err != nil || len(debts) != 0 {
		t.Fatalf("the reserved workspace is still a cleanup debt: %+v, %v", debts, err)
	}
	admission, _, err := s.AgyAdmission(ctx, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	if admission.Registration != 1 || admission.Destination != "ssh://one" || admission.Cutover != cutover.ID || !slices.Equal(admission.Retained, []box.RetainedNamespace{b, c}) {
		t.Fatalf("admission: %+v", admission)
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range [][]box.RetainedNamespace{{b}, {b, c, {Box: "d", Epoch: 1, Digest: "dd"}}, {b, {Box: "c", Epoch: 6, Digest: "dc"}}} {
		evidence, _ := retaining("one", changed...)(ctx, snapshot)
		if problems, err := s.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, time.UnixMilli(2)); err != nil || !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "not exactly those the cutover reserved") }) {
			t.Fatalf("verification with %+v: %v, %v", changed, problems, err)
		}
	}
	evidence, _ := retaining("one", b, c)(ctx, snapshot)
	if problems, err := s.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, time.UnixMilli(3)); err != nil || len(problems) > 0 {
		t.Fatalf("verification on the reserved set: %v, %v", problems, err)
	}
	// Nothing removes a host that holds a reserved workspace.
	if err := s.RemoveHost(ctx, "one"); err == nil {
		t.Fatal("removed a host holding a reserved workspace")
	}
}

// A clean inspection of every compute host does not resolve an ambiguous
// engine identity. Check again in each write, even without a ledger change.
func TestAgyCutoverRechecksEngineIdentity(t *testing.T) {
	for name, change := range map[string]string{
		"duplicate": `UPDATE hosts SET engine_host=1 WHERE name='two'`,
		"unknown":   `UPDATE hosts SET engine_host=NULL WHERE name='two'`,
		"alias":     `UPDATE hosts SET ssh='ssh://one' WHERE name='two'`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one", "two")
			if err := s.SetEngineHost(ctx, 1, true); err != nil {
				t.Fatal(err)
			}
			plan, err := s.PlanAgyCutover(ctx, clean)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			if err := s.AgyCutoverPossible(ctx); !errors.Is(err, ErrAgyCutoverImpossible) {
				t.Fatal("allowed ambiguous identity at preview", err)
			}
			if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) {
				t.Fatal("allowed ambiguous identity at begin", err)
			}
			if _, err := s.writer.Exec(`UPDATE hosts SET engine_host=0,ssh='ssh://two' WHERE name='two'`); err != nil {
				t.Fatal(err)
			}
			cutover, err := begin(ctx, s, clean)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.HostRegistrations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			evidence, _ := clean(ctx, snapshot)
			if problems, err := s.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, time.Now()); err != nil || !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "engine identity") }) {
				t.Fatal("did not flag ambiguity at verification", problems, err)
			}
			if held, _, err := s.AgyCutover(ctx); err != nil || held.Verified {
				t.Fatal("verified with ambiguous identity", err)
			}
		})
	}
}

func TestBeginAgyCutoverRefusesEvenCleanPoolNodes(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	plan, err := s.PlanAgyCutover(ctx, clean)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(`UPDATE hosts SET pool='p'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) || !strings.Contains(err.Error(), "could keep incurring charges") {
		t.Fatal(err)
	}
	if _, begun, err := s.AgyCutover(ctx); err != nil || begun {
		t.Fatal("held a paid node", err)
	}
}

// publishAgy stands in for the switch after a verified cutover: Antigravity serves account a, whose runtime is the live one.
func publishAgy(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.writer.Exec(`UPDATE agy_cutover SET state='verified'; UPDATE provider_activations SET state='active',account='a',generation=1,target='',attempt=0,live_account='a',live_generation=1 WHERE provider='agy'`); err != nil {
		t.Fatal(err)
	}
}

// A host the engine may be on, as every host is until this process tells it apart, admits as the engine's. Its reproof
// carries the published Antigravity activation only when its runtime may serve and that host is the one the engine is on;
// with nothing serving it is the strict inspection, and any doubt is an error.
func TestAgyReproof(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one", "two")
	admit := func(host contract.HostName) box.AgyAdmission {
		t.Helper()
		a, _, err := s.AgyAdmission(ctx, host, false)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if _, err := s.AgyReproof(ctx, admit("one")); err == nil {
		t.Fatal("reproof before the cutover")
	}
	if _, err := begin(ctx, s, clean); err != nil {
		t.Fatal(err)
	}
	if r, err := s.AgyReproof(ctx, admit("one")); err != nil || r.Activation != (private.Activation{}) || r.Cutover == "" || r.Registration != 1 {
		t.Fatalf("reproof while held: %+v, %v", r, err)
	}
	publishAgy(t, s)
	if err := s.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	one := admit("one")
	if !one.Engine {
		t.Fatal("a host not yet told apart from the engine's machine admitted as compute only")
	}
	// Identifying either remote host depends on the same strict inventory.
	// Even the last unidentified registration cannot ask for a local boot.
	for _, name := range []contract.HostName{"two", "one"} {
		if r, err := s.AgyReproof(ctx, admit(name)); err != nil || r.Activation != (private.Activation{}) {
			t.Fatalf("unidentified %s: %+v, %v", name, r, err)
		}
		if err := s.SetEngineHost(ctx, admit(name).Registration, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEngineHost(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AgyReproof(ctx, admit("one")); err == nil {
		t.Fatal("accepted a confirmed engine while another host may be an alias")
	}
	if err := s.SetEngineHost(ctx, 2, false); err != nil {
		t.Fatal(err)
	}
	if admit("two").Engine {
		t.Fatal("a host told apart from the engine's machine admitted as the engine's")
	}
	r, err := s.AgyReproof(ctx, admit("one"))
	if err != nil || r.Activation != (private.Activation{Provider: contract.ProviderAgy, Account: "a", Generation: 1}) || r.Revision == 0 || r.Ledger == 0 {
		t.Fatalf("reproof on the engine's host: %+v, %v", r, err)
	}
	if again, err := s.AgyReproof(ctx, admit("one")); err != nil || again != r {
		t.Fatalf("an unchanged store read another reproof: %+v, %v", again, err)
	}
	if _, err := s.AgyReproof(ctx, admit("two")); err == nil {
		t.Fatal("reproof of a host that is not the engine's")
	}
	stale := admit("one")
	stale.Destination = "ssh://elsewhere"
	if _, err := s.AgyReproof(ctx, stale); err == nil {
		t.Fatal("reproof on a stale registration")
	}
	if _, err := s.writer.Exec(`UPDATE provider_activations SET state='draining' WHERE provider='agy'`); err != nil {
		t.Fatal(err)
	}
	if r, err := s.AgyReproof(ctx, admit("one")); err != nil || r.Activation != (private.Activation{}) {
		t.Fatalf("reproof while draining: %+v, %v", r, err)
	}
}

// At engine start a published Antigravity activation is held when the engine's machine may be a compute host, its runtime
// record and account kept; with every host told apart from it, it keeps serving.
func TestHoldAgyOnEngineHost(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	if _, err := begin(ctx, s, clean); err != nil {
		t.Fatal(err)
	}
	publishAgy(t, s)
	before, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.HoldAgyOnEngineHost(ctx, time.UnixMilli(2)); err != nil {
		t.Fatal(err)
	}
	if after, err := s.ProviderActivations(ctx); err != nil || after.Revision != before.Revision || after.Providers[contract.ProviderAgy].State != contract.ProviderActive {
		t.Fatalf("held with every host told apart from the engine's machine: %+v, %v", after, err)
	}
	if err := s.SetEngineHost(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldAgyOnEngineHost(ctx, time.UnixMilli(3)); err != nil {
		t.Fatal(err)
	}
	after, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agy := after.Providers[contract.ProviderAgy]
	if agy.State != contract.ProviderHeld || agy.Live != agy.Activation || agy.Account != "a" || after.Revision == before.Revision {
		t.Fatalf("after the hold: %+v, revision %d to %d", agy, before.Revision, after.Revision)
	}
}

func TestAgyReproofIdentityCannotFollowReusedRegistration(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	removeHost(t, s, "one")
	if err := s.AddHost(ctx, box.Host{Name: "one", SSH: "ssh://one", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEngineHost(ctx, 1, false); !errors.Is(err, ErrNotFound) {
		t.Fatal("accepted identity from closed registration", err)
	}
	if err := s.AgyCutoverPossible(ctx); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("replacement no longer needs identification", err)
	}
}

// A reproof inside an allocation write must see the same ledger as that
// transaction, not a previous snapshot or the registration high-water mark.
func TestAgyReproofInAllocationWrite(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one", "two")
	if _, err := begin(ctx, s, clean); err != nil {
		t.Fatal(err)
	}
	a, _, err := s.AgyAdmission(ctx, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.AgyReproof(ctx, a)
	if err != nil || before.Ledger != 2 {
		t.Fatalf("before: %+v, %v", before, err)
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A gap in the allocated IDs, then an unrelated move: three closed
	// registrations and two open. The admitted host itself is unchanged.
	if _, err := tx.ExecContext(ctx, `INSERT INTO host_registrations(id,host,ssh,origin,closed_at) VALUES (99,'one','ssh://one','live',1);
		UPDATE hosts SET ssh='ssh://other' WHERE name='two';
		UPDATE hosts SET ssh='ssh://two' WHERE name='two'`); err != nil {
		t.Fatal(err)
	}
	got, err := agyReproof(ctx, tx, a)
	before.Ledger = 8
	if err != nil || got != before {
		t.Fatalf("changed ledger: %+v, %v", got, err)
	}
	a.Registration = 99
	if _, err := agyReproof(ctx, tx, a); err == nil {
		t.Fatal("accepted a closed registration with the same host and destination")
	}
}

func TestHostSetupAdmission(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "full")
	if err := s.AddHost(ctx, box.Host{Name: "exec", SSH: "ssh://exec", ExecOnly: true, NoAgents: true, State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	a, _, err := s.AgyAdmission(ctx, "exec", false)
	if err != nil || !a.ExecOnly || a.Registration != 2 || a.Destination != "ssh://exec" {
		t.Fatal(a, err)
	}
	other := a
	other.ExecOnly = false
	if a.Equal(other) {
		t.Fatal("compute receipt survived role change")
	}
	for _, c := range []struct {
		name           contract.HostName
		route          string
		execOnly, pool bool
	}{
		{"exec", "ssh://other", false, false}, {"other", "ssh://exec", false, false}, {"other", "ssh://full", true, false}, {"new", "ssh://new", false, true},
	} {
		if _, err := s.BeginHostSetup(ctx, c.name, c.route, c.execOnly, c.pool); err == nil {
			t.Fatal("unsafe setup", c)
		}
	}
	if started, err := s.StartPoolNode(ctx, Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil || !started {
		t.Fatal(started, err)
	}
	if _, err := s.BeginHostSetup(ctx, "node", "ssh://exec", false, true); err == nil {
		t.Fatal("pool alias")
	}
	release, err := s.BeginHostSetup(ctx, "node", "ssh://node", false, true)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := s.writer.Exec("UPDATE host_registrations SET ssh='ssh://wrong' WHERE host='exec'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AgyAdmission(ctx, "exec", false); !errors.Is(err, ErrNotFound) {
		t.Fatal("admitted mismatched registration", err)
	}
}

func TestHostSetupFencesCutover(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "full")
	plan, err := s.PlanAgyCutover(ctx, clean)
	if err != nil {
		t.Fatal(err)
	}
	release, err := s.BeginHostSetup(ctx, "new", "ssh://new", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PlanAgyCutover(ctx, clean); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("planned over bare setup", err)
	}
	if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("crossed setup", err)
	}
	release()
	if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("accepted a plan from before setup", err)
	}
	if _, err := begin(ctx, s, clean); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginHostSetup(ctx, "new", "ssh://new", false, false); err == nil {
		t.Fatal("began setup during a hold")
	}
}
