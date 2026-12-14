package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Older active retries cleared their deadline at Dispatch. Their counter
// alone also describes owner work after exhaustion or a non-model failure;
// use the prior cause and attempt count since success to distinguish those.
const legacyModelRetryPending = `(s.model_retry_at=0 AND s.model_retries>0
 AND (SELECT json_extract(body,'$.cause') FROM events WHERE room=s.room AND type='turn.ended'
  AND json_extract(body,'$.session')=s.id AND json_extract(body,'$.outcome')!='stopped' ORDER BY seq DESC LIMIT 1)='model_failed'
 AND s.model_retries=(SELECT COUNT(*) FROM events e WHERE e.room=s.room AND e.type='turn.ended'
  AND json_extract(e.body,'$.session')=s.id AND json_extract(e.body,'$.cause')='model_failed'
  AND e.seq>COALESCE((SELECT MAX(c.seq) FROM events c WHERE c.room=s.room AND c.type='turn.ended'
   AND json_extract(c.body,'$.session')=s.id AND json_extract(c.body,'$.outcome')='completed'),0)))`

// A receipt identifies the first consumer, not necessarily the turn that
// failed. Bind this retry before another dispatch replaces the conversation.
// If publication won the race with settlement, the old reset no longer applies.
func pigRetryOwner(ctx context.Context, tx *sql.Tx, session contract.SessionID, turn contract.TurnID) (activation int64, switched bool, err error) {
	served, err := sessionConversation(ctx, tx, session)
	if err != nil && err != sql.ErrNoRows {
		return 0, false, err
	}
	a := served.Activation
	if served.Turn != turn || served.Generation == "" || served.Harness != contract.HarnessPig || a.Generation <= 0 || a.Account == "" {
		return 0, false, nil
	}
	current, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", a.Provider))
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if current.Activation == a {
		return a.Generation, false, nil
	}
	return 0, current.State == contract.ProviderActive && current.Generation > a.Generation && current.Account != a.Account, nil
}

// The session timer describes the running turn, or the earliest retry when
// idle. Pending retries belong to deliveries, not to the next turn to start.
func nextModelRetry(ctx context.Context, tx *sql.Tx, session contract.SessionID) error {
	// A clear or superseding notice can retire an input without running it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_retry_inputs WHERE session=?1 AND NOT EXISTS (
 SELECT 1 FROM deliveries INDEXED BY deliveries_open WHERE to_kind='session' AND to_id=?1 AND seq=model_retry_inputs.seq AND state='pending' AND state IN ('pending','taken'))`, session); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET (model_retry_at,model_retries)=(
 SELECT due,attempts FROM model_retry_inputs WHERE session=?1 ORDER BY due,seq LIMIT 1)
 WHERE id=?1 AND EXISTS (SELECT 1 FROM model_retry_inputs WHERE session=?1)`, session)
	return err
}

// ReleaseModelRetries makes future proxy-model retries due on the next sweep. Antigravity has its own quota gate.
func (s *Store) ReleaseModelRetries(ctx context.Context, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		return releaseModelRetries(ctx, tx, now, false, nil)
	})
}

// ResumeAccountRetries clears the wait only for work the resumed account
// can serve. Clearing an inactive account cannot wake the replacement's work.
// Before first activation a retry has no account identity: keep the legacy sweep.
func (s *Store) ResumeAccountRetries(ctx context.Context, account contract.AccountID, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var generation int64
		err := tx.QueryRowContext(ctx, `SELECT coalesce(p.generation,0) FROM accounts a LEFT JOIN provider_activations p ON p.provider=a.provider
 WHERE a.id=? AND (p.provider IS NULL OR (p.account=a.id AND p.state=?))`, account, contract.ProviderActive).Scan(&generation)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		return releaseModelRetries(ctx, tx, now, false, &generation)
	})
}

// A session can owe two retries on different harnesses. Neither the current
// box nor the most recent turn identifies which held input to release.
// Only a whole sweep passes nil. Zero selects legacy retries, not all generations.
func releaseModelRetries(ctx context.Context, tx *sql.Tx, now time.Time, agy bool, activation *int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE model_retry_inputs SET due=?1 WHERE due>?1 AND agy=?2 AND (?3 IS NULL OR activation=?3)`, now.UnixMilli(), agy, activation); err != nil {
		return err
	}
	// While a turn runs the timer describes that turn. EndTurn will restore
	// the earliest pending deadline, including any release made here.
	_, err := tx.ExecContext(ctx, `UPDATE sessions AS s SET (model_retry_at,model_retries)=(
 SELECT due,attempts FROM model_retry_inputs WHERE session=s.id ORDER BY due,seq LIMIT 1)
 WHERE s.model_retry_at>?1 AND EXISTS (SELECT 1 FROM model_retry_inputs WHERE session=s.id AND due=?1 AND agy=?2 AND (?3 IS NULL OR activation=?3))`, now.UnixMilli(), agy, activation)
	return err
}

// model_retry_at is a positive deadline, -1 for a deferred failure with no
// scheduled wake, or 0 once settled. Only positive values are timestamps.
// WakeModelRetries returns due failed-turn deliveries to the normal wake path. While an agy account switch is held it skips the agy sessions: they
// are woken after it (FinishAgySwitch makes their retries due), and a wake now would only start a box the gate refuses a turn to.
func (s *Store) WakeModelRetries(ctx context.Context, now time.Time) error {
	if err := s.releaseAgyLimits(ctx, now); err != nil {
		return err
	}
	var due bool
	err := s.Read().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.state='open' AND s.closed_at IS NULL AND r.paused_at IS NULL AND s.model_retry_at>0 AND s.model_retry_at<=? AND NOT EXISTS (SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL) AND NOT EXISTS (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=s.id AND state='pending' AND state IN ('pending','taken') AND wake=1) AND NOT (COALESCE((SELECT held FROM agy_account),0)=1 AND EXISTS (SELECT 1 FROM boxes b WHERE b.session=s.id AND b.harness='agy')))`, now.UnixMilli()).Scan(&due)
	if err != nil || !due {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.id FROM sessions s JOIN rooms r ON r.id=s.room
   WHERE s.state='open' AND s.closed_at IS NULL AND r.paused_at IS NULL
   AND s.model_retry_at>0 AND s.model_retry_at<=?
   AND NOT EXISTS (SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL)
   AND NOT EXISTS (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=s.id AND state='pending' AND state IN ('pending','taken') AND wake=1)
   AND NOT (COALESCE((SELECT held FROM agy_account),0)=1 AND EXISTS (SELECT 1 FROM boxes b WHERE b.session=s.id AND b.harness='agy'))`, now.UnixMilli())
		if err != nil {
			return err
		}
		var ids []contract.SessionID
		for rows.Next() {
			var id contract.SessionID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			// Keep the deadline until Dispatch consumes the wake. The failure
			// remains retrying even if the box cannot start immediately.
			result, err := tx.ExecContext(ctx, `UPDATE deliveries SET wake=1,immediate=1 WHERE to_kind='session' AND to_id=?1 AND state='pending' AND state IN ('pending','taken')
 AND seq IN (SELECT seq FROM model_retry_inputs WHERE session=?1 AND due<=?2)`, id, now.UnixMilli())
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count == 0 {
				if _, err := tx.ExecContext(ctx, "UPDATE sessions SET model_retry_at=-1 WHERE id=?", id); err != nil {
					return err
				}
				if err := nextModelRetry(ctx, tx, id); err != nil {
					return err
				}
				continue
			}
			_, err = tx.ExecContext(ctx, `UPDATE boxes SET want='run' WHERE session=? AND want='stop'`, id)
			if err != nil {
				return err
			}
			s.wakePending = append(s.wakePending, id)
		}
		return nil
	})
}
