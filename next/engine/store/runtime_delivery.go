package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// RuntimeDeliveryDone marks an input read only on the active turn that took it.
// On reconnect the worker's queued output can commit before it re-acknowledges
// a replayed start. Only confirm a read still belonging to that exact turn.
func (s *Store) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, delivery contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		session, _, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn, Delivery: delivery})
		if errors.Is(err, sql.ErrNoRows) && session.Turn != turn {
			if _, _, err := checkConversation(ctx, tx, c, private.Pin{Output: turn}); err != nil {
				return err
			}
			var one int
			return tx.QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=? AND turn=? AND seq=? AND state='read'`, c.Session, turn, delivery).Scan(&one)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET state='read' WHERE to_kind='session' AND to_id=? AND turn=? AND seq=?`, c.Session, turn, delivery)
		return err
	})
}

// StoppedBeforeRead identifies the preflight failure where a named stop is
// waiting for the harness to accept a prompt it never received.
func (s *Store) StoppedBeforeRead(ctx context.Context, session contract.SessionID, turn contract.TurnID) (bool, error) {
	var stopped bool
	err := s.Read().QueryRowContext(ctx, `SELECT stop_requested_at IS NOT NULL AND NOT EXISTS (
 SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=?1 AND turn=?2 AND queue IS NULL AND state='read')
 FROM turns WHERE session=?1 AND id=?2 AND ended_at IS NULL`, session, turn).Scan(&stopped)
	return stopped, err
}
