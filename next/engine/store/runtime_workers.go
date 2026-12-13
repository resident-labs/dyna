package store

import (
	"context"
	"database/sql"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// ClaimWorker runs before the first host command. Only its first caller may
// create a worker. After a crash at any later point, the only safe operation is
// to resume the exact generation or retire it. A lost first launch is not proof
// that the provider never saw a prompt.
func (s *Store) ClaimWorker(ctx context.Context, c private.Conversation) (bool, error) {
	var created bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		serves, err := s.ActivationServesTx(ctx, tx, c.Activation)
		if err != nil {
			return err
		}
		if !serves {
			return ErrConversationHeld
		}
		var current Conversation
		if c.Agent == "" {
			current, err = sessionConversation(ctx, tx, c.Session)
		} else {
			current, err = agentConversation(ctx, tx, c.Session, c.Agent)
		}
		if err != nil {
			return err
		}
		if current.Generation != c.Generation || current.Activation != c.Activation || current.Workspace != c.Workspace {
			return ErrTurnConflict
		}
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions s JOIN boxes b ON b.session=s.id JOIN box_workspaces w ON w.box=b.id WHERE s.id=? AND s.state='open' AND s.closed_at IS NULL AND b.state='ready' AND w.generation=?`, c.Session, c.Workspace).Scan(&one); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES(?,?,?,?,?,?) ON CONFLICT(session,agent,generation) DO NOTHING`, c.Session, c.Agent, c.Generation, c.Activation.Provider, c.Activation.Account, c.Activation.Generation)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		created = n == 1
		return nil
	})
	return created, err
}

// A worker claim deliberately outlives the binding, session and even room. Its
// activation and generation are all the host needs to prove it has stopped.
type RuntimeWorker struct {
	Session           contract.SessionID
	Agent, Generation string
	Activation        private.Activation
}

// RetiringWorkers returns claims that no longer have an owner. A generation is
// never reused, so checking for its absence is stable after the read transaction.
func (s *Store) RetiringWorkers(ctx context.Context, session contract.SessionID) ([]RuntimeWorker, error) {
	rows, err := s.Read().QueryContext(ctx, `SELECT r.session,r.agent,r.generation,r.provider,r.account,r.activation FROM runtime_workers r
 WHERE (?1='' OR r.session=?1) AND NOT EXISTS (
  SELECT 1 FROM session_conversations c WHERE r.agent='' AND c.session=r.session AND c.generation=r.generation
  UNION ALL SELECT 1 FROM agent_conversations a WHERE r.agent<>'' AND a.session=r.session AND a.name=r.agent AND a.generation=r.generation
 )`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var workers []RuntimeWorker
	for rows.Next() {
		var w RuntimeWorker
		if err := rows.Scan(&w.Session, &w.Agent, &w.Generation, &w.Activation.Provider, &w.Activation.Account, &w.Activation.Generation); err != nil {
			return nil, err
		}
		workers = append(workers, w)
	}
	return workers, rows.Err()
}

func (s *Store) ForgetWorker(ctx context.Context, w RuntimeWorker) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM runtime_workers WHERE session=? AND agent=? AND generation=? AND activation=?`, w.Session, w.Agent, w.Generation, w.Activation.Generation)
		return err
	})
}

// EndLostConversation fences the worker even if shutdown is interrupted.
// Preserve workspace identity for the recovery notice. EndTurn has already
// recorded which deliveries this generation acknowledged before it failed.
func (s *Store) EndLostConversation(ctx context.Context, session contract.SessionID, out contract.TurnOutputRequest, event contract.Event) error {
	return s.EndTurn(ctx, session, out, event, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE session_conversations SET generation='',recovery='' WHERE session=? AND turn=?`, session, out.Turn)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM session_handoffs WHERE session=?`, session)
		return err
	})
}
