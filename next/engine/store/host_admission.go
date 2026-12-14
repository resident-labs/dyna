package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// HostAdmission returns the host's open registration, exec-only role, and
// retained boxes in one read-only snapshot.
func (s *Store) HostAdmission(ctx context.Context, host contract.HostName) (box.HostAdmission, error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return box.HostAdmission{}, err
	}
	defer tx.Rollback()
	return hostAdmission(ctx, tx, host)
}

func hostAdmission(ctx context.Context, q sqlQuery, host contract.HostName) (out box.HostAdmission, err error) {
	err = q.QueryRowContext(ctx, "SELECT r.id,r.ssh,h.exec_only FROM host_registrations r JOIN hosts h ON h.name=r.host AND h.ssh=r.ssh WHERE r.host=? AND r.closed_at=0 AND r.ssh!=''", host).Scan(&out.Registration, &out.Destination, &out.ExecOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("host %s: %w", host, ErrNotFound)
	}
	if err != nil {
		return out, err
	}
	out.Retained, err = listIDs[contract.BoxID](ctx, q, "SELECT box FROM retained_boxes WHERE host=? ORDER BY box", host)
	return out, err
}

// permitsPlacement ensures managed compute never lands on an exec-only host.
func permitsPlacement(ctx context.Context, q sqlQuery, host contract.HostName) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hosts WHERE name=? AND NOT exec_only)`, host).Scan(&ok)
	return ok, err
}

// CheckRunnerPlacement is a final role check while CI holds admission and
// its published runner list.
func (s *Store) CheckRunnerPlacement(ctx context.Context, host contract.HostName) (bool, error) {
	return permitsPlacement(ctx, s.Read(), host)
}
