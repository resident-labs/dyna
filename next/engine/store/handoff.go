package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// handoff runs before opening the next turn, even if a profile edit was the only
// reason the idle stream woke. One outgoing generation gets at most one request.
// Once claimed it must retire, even if the destination changes back before use.
func (d *conversationDispatch) handoff(ctx context.Context, s *Store, tx *sql.Tx, session contract.SessionID, prev Conversation, request contract.TurnID, now time.Time) error {
	if prev.Generation == "" || prev.Activation.Account == "" || prev.Harness != contract.HarnessPig {
		return nil
	}
	next := d.Binding
	// Account changes have no outgoing call. The old identity must not be
	// consulted, including after an A -> B -> A on one account provider.
	eligible := next.Activation.Account != "" && (prev.Activation == next.Activation || prev.Activation.Provider != next.Activation.Provider)
	if eligible && !prev.Compatible(next) {
		if err := s.CheckActivation(ctx, tx, prev.Activation); errors.Is(err, ErrAdmissionStale) {
			eligible = false
		} else if err != nil {
			return err
		}
	}
	var target []byte
	var answer sql.NullString
	var expires int64
	err := tx.QueryRowContext(ctx, `SELECT target,summary,expires FROM session_handoffs WHERE session=? AND generation=?`, session, prev.Generation).Scan(&target, &answer, &expires)
	if err == nil {
		d.retiring = true
		var claimed ConversationBinding
		if err := json.Unmarshal(target, &claimed); err != nil {
			return err
		}
		if eligible && claimed.Compatible(next) {
			if answer.Valid {
				d.summary = answer.String
				return nil
			}
			if now.UnixMilli() < expires && d.Live == prev.Generation {
				d.WaitUntil = time.UnixMilli(expires)
				return nil
			}
		}
		// Lost connection, timeout, or superseded target. Close the request so a
		// late result cannot be accepted on a subsequent return to the same model.
		_, err = tx.ExecContext(ctx, `UPDATE session_handoffs SET summary='' WHERE session=? AND generation=?`, session, prev.Generation)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !eligible || prev.Compatible(next) || d.Live != prev.Generation {
		return nil
	}
	var completed bool
	if err := tx.QueryRowContext(ctx, `SELECT outcome='completed' FROM turns WHERE id=? AND session=?`, prev.Turn, session).Scan(&completed); err != nil {
		return err
	}
	if !completed {
		return nil
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	// Allow a 30-second model call to finish and report its result.
	d.WaitUntil = now.Add(contract.HandoffTimeout + contract.HandoffGrace)
	d.Ask = &contract.HandoffAsk{Generation: prev.Generation, Request: string(request)}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_handoffs(session,generation,request,target,expires) VALUES(?,?,?,?,?)
 ON CONFLICT(session) DO UPDATE SET generation=excluded.generation,request=excluded.request,target=excluded.target,expires=excluded.expires,summary=NULL,carrier=''`, session, prev.Generation, d.Ask.Request, raw, d.WaitUntil.UnixMilli())
	return err
}

// CheckHandoff is the only non-turn model permission: a private, unexpired
// summary on the generation being retired, never a tool call.
func (s *Store) CheckHandoff(ctx context.Context, session contract.SessionID, generation, request string) error {
	var one int
	return s.Read().QueryRowContext(ctx, `SELECT 1 FROM session_handoffs h JOIN session_conversations c ON c.session=h.session AND c.generation=h.generation
 JOIN sessions s ON s.id=h.session JOIN rooms r ON s.room=r.id
 WHERE h.session=? AND h.generation=? AND h.request=? AND h.summary IS NULL AND h.expires>? AND h.carrier='' AND s.state='open' AND r.paused_at IS NULL`, session, generation, request, time.Now().UnixMilli()).Scan(&one)
}

// FinishHandoff never posts a reply or schedules an idle session. Duplicates and
// late results are harmless: a clear removes the pending row in its transaction.
func (s *Store) FinishHandoff(ctx context.Context, session contract.SessionID, result contract.HandoffResultRequest, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		updated, err := tx.ExecContext(ctx, `UPDATE session_handoffs SET summary=? WHERE session=? AND generation=? AND request=? AND summary IS NULL AND expires>? AND carrier=''`, result.Summary, session, result.Generation, result.Request, now.UnixMilli())
		if err != nil {
			return err
		}
		n, err := updated.RowsAffected()
		if n > 0 {
			s.wakePending = append(s.wakePending, session)
		}
		return err
	})
}
