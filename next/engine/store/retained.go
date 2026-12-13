package store

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// Retention survives deletion of the room, its events and any cleanup debts.
// A decision spanning all allocations (e.g. restart) leaves host empty.
func retained(ctx context.Context, q sqlQuery, host contract.HostName, id contract.BoxID) (bool, error) {
	var held bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retained_boxes WHERE box=?1 AND (?2='' OR host=?2))`, id, host).Scan(&held)
	return held, err
}

var ErrBoxRetained = errors.New("box is retained; leave its containers and storage untouched")

// CheckBoxAccess also protects container-only cleanup, which cannot infer
// permission from a refusal to remove volumes.
func (s *Store) CheckBoxAccess(ctx context.Context, host contract.HostName, id contract.BoxID) error {
	held, err := retained(ctx, s.Read(), host, id)
	if err != nil {
		return err
	}
	if held {
		return ErrBoxRetained
	}
	return nil
}
