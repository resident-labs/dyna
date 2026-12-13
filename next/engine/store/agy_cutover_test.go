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

// Evidence is recorded with every host registered when it is recorded: one the verifier left out is unverified, and the
// cutover is verified only when every recorded host is.
func TestRecordAgyEvidenceCoversRegisteredHosts(t *testing.T) {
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
	if _, verified, err := s.RecordAgyEvidence(ctx, cutover.ID, nil, time.UnixMilli(2)); err != nil || verified {
		t.Fatalf("no evidence verified the cutover: %v", err)
	}
	for _, name := range []contract.HostName{"one", "late"} {
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady}); err != nil {
			t.Fatal(err)
		}
	}
	recorded, verified, err := s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{{Host: "one", Verified: true}}, time.UnixMilli(3))
	if err != nil {
		t.Fatal(err)
	}
	if verified || !slices.ContainsFunc(recorded, func(e AgyHostEvidence) bool { return e.Host == "late" && !e.Verified }) {
		t.Fatalf("a registered host the verification left out did not block it: %+v", recorded)
	}
	if held, _, err := s.AgyCutover(ctx); err != nil || held.Verified {
		t.Fatalf("the cutover was verified: %+v, %v", held, err)
	}
	if _, verified, err := s.RecordAgyEvidence(ctx, cutover.ID, []AgyHostEvidence{{Host: "one", Verified: true}, {Host: "late", Verified: true}}, time.UnixMilli(4)); err != nil || !verified {
		t.Fatalf("full evidence did not verify the cutover: %v", err)
	}
	hosts, err := s.AgyVerifiedHosts(ctx, cutover.ID)
	if err != nil || !slices.Equal(hosts, []contract.HostName{"late", "one"}) {
		t.Fatalf("verified hosts: %v, %v", hosts, err)
	}
	if held, _, err := s.AgyCutover(ctx); err != nil || !held.Verified {
		t.Fatalf("the cutover is not verified: %+v, %v", held, err)
	}
}
