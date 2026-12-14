package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// EnginePlacement belongs to one admission pass, never to the host or the
// allocated work. Current checks only the local transport and revocation
// signals; it must not take a lock or consult the store on the writer.
type EnginePlacement struct {
	Host      contract.HostName
	Admission box.AgyAdmission
	Witness   AgyReproof
	Current   func() bool
}

// AgyAdmission.Engine includes unidentified hosts, and even an unverified
// cutover can have a strict (zero activation) witness. Neither may take work.
const placementEngine = `SELECT h.name FROM hosts h
 JOIN host_registrations r ON r.host=h.name AND r.closed_at=0 AND r.ssh=h.ssh AND r.ssh!=''
 WHERE h.engine_host=1 AND h.state='ready' AND NOT h.exec_only
 AND NOT EXISTS(SELECT 1 FROM hosts WHERE name!=h.name AND engine_host IS NOT 0)
 AND EXISTS(SELECT 1 FROM agy_cutover WHERE state='verified')`

// PlacementEngine finds the one host worth inspecting before taking admission.
func (s *Store) PlacementEngine(ctx context.Context) (contract.HostName, error) {
	var name contract.HostName
	err := s.Read().QueryRowContext(ctx, placementEngine).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// Check the live role even when no observation was supplied. A machine can
// change identity or registration while the caller waits for admission.
func permitsPlacement(ctx context.Context, q sqlQuery, host contract.HostName, p *EnginePlacement) (bool, error) {
	if p == nil || p.Host != host {
		var ordinary bool
		err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM agy_cutover) OR EXISTS(SELECT 1 FROM hosts WHERE name=? AND engine_host=0)`, host).Scan(&ordinary)
		return ordinary, err
	}
	var eligible bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(`+placementEngine+` AND h.name=?)`, host).Scan(&eligible); err != nil || !eligible {
		return false, err
	}
	a, err := agyAdmission(ctx, q, host)
	if err != nil || !a.Equal(p.Admission) {
		return false, err
	}
	witness, err := agyReproof(ctx, q, a)
	return err == nil && witness == p.Witness && p.Current(), err
}

// CheckEnginePlacement rechecks the same evidence before touching a source.
// The allocation writer repeats it against its own transaction.
func (s *Store) CheckEnginePlacement(ctx context.Context, p *EnginePlacement) (bool, error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	return permitsPlacement(ctx, tx, p.Host, p)
}

// CheckRunnerPlacement is a final role check while CI holds admission and
// its published runner list. CI has no off-lock engine observation yet.
func (s *Store) CheckRunnerPlacement(ctx context.Context, host contract.HostName) (bool, error) {
	return permitsPlacement(ctx, s.Read(), host, nil)
}
