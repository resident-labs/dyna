package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// OpenRuntimeConversation runs once per worker process. A strict resume can
// reopen the same HOME after a crash. That new runner needs the start even if
// its predecessor read it. Forget the proof before answering hello, so another
// disconnect before the start cannot strand the new runner.
func (s *Store) OpenRuntimeConversation(ctx context.Context, c private.Conversation) (Session, Conversation, error) {
	if c.Agent != "" {
		return s.CheckConversation(ctx, c, private.Pin{})
	}
	var session Session
	var current Conversation
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		session, current, err = checkConversation(ctx, tx, c, private.Pin{})
		if err != nil || !current.StartReceived {
			return err
		}
		current.StartReceived = false
		return saveRuntimeBinding(ctx, tx, c.Session, current)
	})
	return session, current, err
}

func saveRuntimeBinding(ctx context.Context, tx *sql.Tx, session contract.SessionID, current Conversation) error {
	raw, err := json.Marshal(current.ConversationBinding)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE session_conversations SET binding=? WHERE session=? AND turn=?`, raw, session, current.Turn)
	return err
}

// RuntimeDeliveryDone marks an input read only on the active turn that took it.
// On reconnect the worker's queued output can commit before it re-acknowledges
// a replayed start. Only confirm a read still belonging to that exact turn.
func (s *Store) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, delivery contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		session, current, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn, Delivery: delivery})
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
		var initial bool
		err = tx.QueryRowContext(ctx, `UPDATE deliveries SET state='read' WHERE to_kind='session' AND to_id=? AND turn=? AND seq=? RETURNING queue IS NULL`, c.Session, turn, delivery).Scan(&initial)
		if err != nil || !initial || current.StartReceived {
			return err
		}
		current.StartReceived = true
		return saveRuntimeBinding(ctx, tx, c.Session, current)
	})
}
