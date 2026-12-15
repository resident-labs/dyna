package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// RuntimePreflight is stored in the turn binding. A turn inherited from a
// previous engine version has no proof of where the worker is in startup.
type RuntimePreflight string

const (
	RuntimeInherited RuntimePreflight = ""
	RuntimeWaiting   RuntimePreflight = "waiting"
	RuntimeGranted   RuntimePreflight = "granted"
	RuntimeStopping  RuntimePreflight = "stopping"
)

// RuntimeChannel checks the binding at each GET. An inherited worker can
// block reading a named stop until its queued output is acknowledged. Send
// that stop alone, with no replay to overtake. On a new link repeat it:
// only the same link knows it wrote the whole response successfully.
func (s *Store) RuntimeChannel(ctx context.Context, c private.Conversation, drained contract.TurnID) (inherited, stop contract.TurnID, err error) {
	session, current, err := s.CheckConversation(ctx, c, private.Pin{})
	if err != nil || c.Agent != "" || session.Turn == "" || current.Preflight != RuntimeInherited && current.Preflight != RuntimeStopping {
		return "", "", err
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		session, current, err := checkConversation(ctx, tx, c, private.Pin{})
		if err != nil || session.Turn == "" || current.Turn != session.Turn {
			return err
		}
		switch current.Preflight {
		case RuntimeStopping:
			if drained == current.Turn {
				current.Preflight = RuntimeWaiting
				return saveRuntimeBinding(ctx, tx, c.Session, current)
			}
			stop = current.Turn
		case RuntimeInherited:
			var requested bool
			if err := tx.QueryRowContext(ctx, `SELECT stop_requested_at IS NOT NULL FROM turns WHERE id=?`, current.Turn).Scan(&requested); err != nil {
				return err
			}
			if !requested {
				inherited = current.Turn
				return nil
			}
			stop = current.Turn
			current.Preflight = RuntimeStopping
			return saveRuntimeBinding(ctx, tx, c.Session, current)
		}
		return nil
	})
	return inherited, stop, err
}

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
		if err != nil || current.Preflight == RuntimeWaiting {
			return err
		}
		current.Preflight = RuntimeWaiting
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

// GrantRuntimeContext records that this worker owns the current start. The
// worker cannot pass preflight until this write commits and it gets the reply.
func (s *Store) GrantRuntimeContext(ctx context.Context, c private.Conversation, turn contract.TurnID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, current, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn})
		if err != nil {
			return err
		}
		current.Preflight = RuntimeGranted
		return saveRuntimeBinding(ctx, tx, c.Session, current)
	})
}

// RuntimeDeliveryDone marks an input read only on the active turn that took it.
// A buffered replay may repeat a receipt after settlement. On failure the
// delivery can already belong to the retry. Only confirm the old read.
func (s *Store) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, delivery contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		session, _, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn, Delivery: delivery})
		if errors.Is(err, sql.ErrNoRows) && session.Turn != turn {
			if _, _, err := checkConversation(ctx, tx, c, private.Pin{Output: turn}); err != nil {
				return err
			}
			var one int
			return tx.QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=?1 AND turn=?2 AND seq=?3 AND state='read'
 UNION ALL SELECT 1 FROM conversation_receipts WHERE session=?1 AND confirmed_turn=?2 AND seq=?3`, c.Session, turn, delivery).Scan(&one)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET state='read' WHERE to_kind='session' AND to_id=? AND turn=? AND seq=?`, c.Session, turn, delivery)
		return err
	})
}
