package store

import (
	"context"
	"database/sql"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// RuntimeDeliveryDone marks delivery read for the runtime conversation c's turn, checking in the same write that the turn
// is still c's active one and took the delivery: a retry may already have given the same input to another turn. It refuses
// as CheckConversation does.
func (s *Store) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, delivery contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, _, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn, Delivery: delivery}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='read' WHERE to_kind='session' AND to_id=? AND turn=? AND seq=?`, c.Session, turn, delivery)
		return err
	})
}
