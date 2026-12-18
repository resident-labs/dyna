package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

var ErrAdmissionStopped = errors.New("stopped before provider admission")

// A fresh generation and a turn known not to have run are different: a new
// turn can be waiting for an old parked conversation.
type WorkerClaim struct {
	Fresh        bool
	Pending      contract.TurnID
	AgentStarted bool // this attempt already reported its transcript before reconnect
}

// ClaimWorker admits a turn before the first host command or delivery to a
// live link. Only the first caller for this generation may create a worker.
// After a crash at any later point, resume that generation or retire it: a
// lost launch is not proof that the provider never saw a prompt.
func (s *Store) ClaimWorker(ctx context.Context, c private.Conversation, turn contract.TurnID) (WorkerClaim, error) {
	var claim WorkerClaim
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, _, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn}); err != nil {
			return err
		}
		if c.Agent == "" {
			// Serialize the launch decision with RequestTurnStop. Consume proof
			// before talking to the host, never after an ambiguous disconnect.
			var stopped bool
			err := tx.QueryRowContext(ctx, `DELETE FROM runtime_admissions WHERE turn=?1 RETURNING (SELECT stop_requested_at IS NOT NULL FROM turns WHERE id=?1)`, turn).Scan(&stopped)
			if err == nil {
				if stopped {
					return ErrAdmissionStopped
				}
				// Check again on every capacity retry. Without this marker a
				// strict resume may still owe the engine a result or a stop.
				if err := checkTaskAdmission(ctx, tx, c.Session); errors.Is(err, ErrTaskEnded) {
					return ErrAdmissionStopped
				} else if err != nil {
					return err
				}
				claim.Pending = turn
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES(?,?,?,?,?,?) ON CONFLICT(session,agent,generation) DO NOTHING`, c.Session, c.Agent, c.Generation, c.Activation.Provider, c.Activation.Account, c.Activation.Generation)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		claim.Fresh = n == 1
		if c.Agent != "" {
			if err := tx.QueryRowContext(ctx, `SELECT transcript<>'' FROM agents WHERE session=? AND id=?`, c.Session, turn).Scan(&claim.AgentStarted); err != nil {
				return err
			}
			// A recorded start proves the worker exists even if its claim
			// was missing. Repair the claim without authorizing creation.
			if claim.AgentStarted {
				claim.Fresh = false
			}
		}
		return nil
	})
	return claim, err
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
 WHERE (?1='' OR r.session=?1)
 AND NOT EXISTS (SELECT 1 FROM provider_refreshes f WHERE f.generation=r.activation AND f.workers IS NOT NULL)
 AND NOT EXISTS (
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

func forgetWorker(ctx context.Context, tx *sql.Tx, w RuntimeWorker) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM runtime_workers WHERE session=? AND agent=? AND generation=? AND activation=?`, w.Session, w.Agent, w.Generation, w.Activation.Generation)
	return err
}

func (s *Store) ForgetWorker(ctx context.Context, w RuntimeWorker) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return forgetWorker(ctx, tx, w) })
}

// RefuseWorker rolls back only the state consumed by this claim. Only an
// explicit pre-handshake refusal proves the host didn't admit this attempt.
func (s *Store) RefuseWorker(ctx context.Context, c private.Conversation, claim WorkerClaim) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if claim.Pending != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_admissions(turn) SELECT id FROM turns WHERE id=? AND ended_at IS NULL`, claim.Pending); err != nil {
				return err
			}
		}
		if claim.Fresh {
			return forgetWorker(ctx, tx, RuntimeWorker{Session: c.Session, Agent: c.Agent, Generation: c.Generation, Activation: c.Activation})
		}
		return nil
	})
}

// ReplaceExpiredWorker preserves the unopened turn and its stop fence. The
// turn ID is a fresh worker generation because this turn reused a prior one.
// A reconnect after commit sees both the new binding and the pending admission.
func (s *Store) ReplaceExpiredWorker(ctx context.Context, c private.Conversation, turn contract.TurnID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var jobs int
		err := tx.QueryRowContext(ctx, `SELECT s.shell_jobs FROM sessions s JOIN session_conversations c ON c.session=s.id JOIN turns t ON t.id=c.turn
 WHERE s.id=? AND c.generation=? AND c.turn=? AND t.ended_at IS NULL`, c.Session, c.Generation, turn).Scan(&jobs)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		notice, err := recoveryNotice(ctx, tx, c.Session, c.Workspace, c.Workspace, jobs)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_conversations SET generation=turn,recovery=? WHERE session=?`, notice, c.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turn_conversations SET generation=turn WHERE turn=?`, turn); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runtime_admissions(turn) VALUES(?)`, turn)
		return err
	})
}

// EndLostConversation fences the worker even if shutdown is interrupted.
// Preserve workspace identity for the recovery notice. EndTurn has already
// recorded which deliveries this generation acknowledged before it failed.
func (s *Store) EndLostConversation(ctx context.Context, session contract.SessionID, out contract.TurnOutputRequest, event contract.Event, lostGeneration int64) error {
	return s.endTurn(ctx, session, out, event, lostGeneration, nil, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE session_conversations SET generation='',recovery='' WHERE session=? AND turn=?`, session, out.Turn)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM session_handoffs WHERE session=?`, session)
		return err
	})
}
