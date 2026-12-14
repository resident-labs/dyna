package store

import (
	"context"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

var ErrTaskEnded = errors.New("the task ended; no new work can start in this session")

// CheckTaskAdmission is for work that leaves the engine. Store writes use
// checkTaskAdmission inside their own transaction, not a prior read. Checking
// the clock here keeps a delayed expiry notice from extending the mandate.
func (s *Store) CheckTaskAdmission(ctx context.Context, session contract.SessionID) error {
	return checkTaskAdmission(ctx, s.Read(), session)
}

func checkTaskAdmission(ctx context.Context, q sqlQuery, session contract.SessionID) error {
	var ended bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_sessions m JOIN task_cycles c ON c.lead=m.lead
 WHERE m.session=? AND (c.state!='running' OR c.deadline<=?))`, session, time.Now().UnixMilli()).Scan(&ended); err != nil {
		return err
	}
	if ended {
		return ErrTaskEnded
	}
	return nil
}

// A task's lead stays directly under root with its own goal. Nested sessions
// and their goals may move within the same assignment, never out of it.
func checkTaskMove(ctx context.Context, tx sqlQuery, from, to contract.SessionID) error {
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT lead FROM task_sessions WHERE session=?1) IS (SELECT lead FROM task_sessions WHERE session=?2)
 AND NOT EXISTS(SELECT 1 FROM task_cycles WHERE lead=?1)`, from, to).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return ErrTreeForbidden
	}
	return nil
}
