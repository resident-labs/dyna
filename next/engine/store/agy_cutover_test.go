package store

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// The cutover begins once and for good: it governs Antigravity with a held row that serves nothing, moving the revision so
// any admission read before it is stale; beginning it again changes nothing.
func TestBeginAgyCutoverHoldsAntigravity(t *testing.T) {
	ctx := t.Context()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.BeginAgyCutover(ctx, time.UnixMilli(1))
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
	again, err := s.BeginAgyCutover(ctx, time.UnixMilli(2))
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

// Evidence is recorded against every host the ledger ever held and each host's current registration: a host the verifier
// left out is unverified, and so is evidence for a host registered again since it was inspected. The cutover is verified
// only when every recorded host is.
func TestRecordAgyEvidenceCoversTheLedger(t *testing.T) {
	ctx := t.Context()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cutover, err := s.BeginAgyCutover(ctx, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.RecordAgyEvidence(ctx, cutover.ID, nil, time.UnixMilli(2)); err != nil || got.Verified || got.PartialHistory {
		t.Fatalf("no evidence: %+v, %v", got, err)
	}
	for _, name := range []contract.HostName{"one", "late"} {
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady}); err != nil {
			t.Fatal(err)
		}
	}
	registrations, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	one := AgyHostEvidence{Host: "one", Registration: registrations["one"], Verified: true}
	late := AgyHostEvidence{Host: "late", Registration: registrations["late"], Verified: true}
	got, err := s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{one}, time.UnixMilli(3))
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || !slices.ContainsFunc(got.Hosts, func(e AgyHostEvidence) bool { return e.Host == "late" && !e.Verified }) {
		t.Fatalf("a registered host the verification left out did not block it: %+v", got)
	}
	// "late" is removed and another machine registered under its name after it was inspected.
	if err := s.RemoveHost(ctx, "late"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddHost(ctx, box.Host{Name: "late", SSH: "ssh://other", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	got, err = s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{one, late}, time.UnixMilli(4))
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || !slices.ContainsFunc(got.Hosts, func(e AgyHostEvidence) bool { return e.Host == "late" && !e.Verified }) {
		t.Fatalf("evidence of a replaced registration verified it: %+v", got)
	}
	// A host removed for good stays in the ledger: nothing verifies it.
	if err := s.RemoveHost(ctx, "late"); err != nil {
		t.Fatal(err)
	}
	if got, err = s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{one}, time.UnixMilli(5)); err != nil || got.Verified {
		t.Fatalf("a removed host left the ledger: %+v, %v", got, err)
	}
	if held, _, err := s.AgyCutover(ctx); err != nil || held.Verified {
		t.Fatalf("the cutover was verified: %+v, %v", held, err)
	}
}

// With every ledger host verified on its current registration, the cutover is verified.
func TestRecordAgyEvidenceVerifies(t *testing.T) {
	ctx := t.Context()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cutover, err := s.BeginAgyCutover(ctx, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []contract.HostName{"one", "two"} {
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady}); err != nil {
			t.Fatal(err)
		}
	}
	registrations, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{{Host: "one", Registration: registrations["one"], Verified: true}, {Host: "two", Registration: registrations["two"], Verified: true}}, time.UnixMilli(2))
	if err != nil || !got.Verified {
		t.Fatalf("full evidence did not verify the cutover: %+v, %v", got, err)
	}
	hosts, err := s.AgyVerifiedHosts(ctx, cutover.ID)
	if err != nil || !slices.Equal(hosts, []contract.HostName{"one", "two"}) {
		t.Fatalf("verified hosts: %v, %v", hosts, err)
	}
	if held, _, err := s.AgyCutover(ctx); err != nil || !held.Verified {
		t.Fatalf("the cutover is not verified: %+v, %v", held, err)
	}
}

// A store upgraded to the host ledger has no record of the hosts it had before: the cutover never verifies on it, however
// clean every host it knows is.
func TestPreLedgerStoreNeverVerifies(t *testing.T) {
	dir := floorStore(t, nil)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err := s.AddHost(ctx, box.Host{Name: "one", SSH: "ssh://one", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	cutover, err := s.BeginAgyCutover(ctx, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	registrations, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{{Host: "one", Registration: registrations["one"], Verified: true}}, time.UnixMilli(2))
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || !got.PartialHistory {
		t.Fatalf("a pre-ledger store verified the cutover: %+v", got)
	}
	if held, _, err := s.AgyCutover(ctx); err != nil || held.Verified {
		t.Fatalf("the cutover was verified: %+v, %v", held, err)
	}
}
