package store

import (
	"context"
	"database/sql"

	"github.com/resident-labs/dyna/contract"
)

// RuntimeDeliveryDone checks ownership in the same write that consumes the
// delivery. A retry may already have assigned the same sequence to another turn.
func (s *Store) RuntimeDeliveryDone(ctx context.Context, session contract.SessionID, turn contract.TurnID, generation, workspace string, seq contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='read'
   WHERE to_kind='session' AND to_id=?1 AND turn=?2 AND seq=?3 AND state IN ('taken','read')
   AND EXISTS(SELECT 1 FROM session_conversations c JOIN boxes b ON b.session=c.session
   JOIN box_workspaces w ON w.box=b.id WHERE c.session=?1 AND c.turn=?2 AND c.generation=?4
   AND c.workspace=?5 AND w.generation=c.workspace AND b.state='ready')`, session, turn, seq, generation, workspace)
		return noRows(result, err, sql.ErrNoRows)
	})
}
