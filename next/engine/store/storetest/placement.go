package storetest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// EngineObserver uses real store fences and a scripted transport. Identify
// the engine only after the verified strict cutover; the first activation
// refusal on an already identified engine is unchanged.
func EngineObserver(t testing.TB, st *store.Store, name contract.HostName) *PlacementObserver {
	t.Helper()
	ctx := t.Context()
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE hosts SET ssh='user@'||name WHERE ssh=''`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	held := BeginAgyCutover(t, st)
	snapshot, err := st.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var evidence []store.AgyHostEvidence
	var registration int64
	for _, r := range snapshot.Open() {
		evidence = append(evidence, store.AgyHostEvidence{Host: r.Host, Registration: r.ID, Verified: true})
		if r.Host == name {
			registration = r.ID
		}
	}
	if problems, err := st.RecordAgyEvidence(ctx, held.ID, snapshot.Revision, evidence, time.Now()); err != nil || len(problems) > 0 {
		t.Fatal(problems, err)
	}
	if err := st.SetEngineHost(ctx, registration, true); err != nil {
		t.Fatal(err)
	}
	return &PlacementObserver{store: st, Current: func() bool { return true }}
}

type PlacementObserver struct {
	store   *store.Store
	Calls   int
	During  func()
	Current func() bool
}

func (o *PlacementObserver) ProbeHealth(contract.HostName) contract.HostHealth {
	return contract.HostHealthy
}
func (o *PlacementObserver) ObservePlacement(ctx context.Context, name contract.HostName) (*store.EnginePlacement, error) {
	o.Calls++
	a, _, err := o.store.AgyAdmission(ctx, name, false)
	if err != nil {
		return nil, err
	}
	witness, err := o.store.AgyReproof(ctx, a)
	if err != nil {
		return nil, err
	}
	if o.During != nil {
		o.During()
	}
	return &store.EnginePlacement{Host: name, Admission: a, Witness: witness, Current: o.Current}, nil
}
