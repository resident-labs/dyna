package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

var (
	ErrRefreshBusy  = errors.New("provider has outstanding work or work whose provider is unknown")
	ErrRefreshStale = errors.New("the account and generation must match the active published runtime; preview again")
)

// BeginProviderRefresh closes the route without a drain. A zero generation
// previews the same checks but reserves nothing. The caller fences model
// requests while the writer fences dispatch, including turns not yet admitted
// by a worker. The revision change invalidates every pre-refresh admission.
func (s *Store) BeginProviderRefresh(ctx context.Context, target private.AccountBinding, generation int64, now time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	if !s.dispatchMu.TryRLock() {
		return before, attempt, ErrRefreshBusy
	}
	defer s.dispatchMu.RUnlock()
	if s.draining {
		return before, attempt, context.Canceled
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		query := `SELECT ` + activationColumns + ` FROM provider_activations p WHERE provider=? AND account=?`
		args := []any{target.Account.Provider, target.Account.ID}
		if target.Account.Provider == contract.ProviderVibe {
			query += ` AND EXISTS (SELECT 1 FROM vibe_accounts WHERE id=p.account)`
		} else {
			query += ` AND EXISTS (SELECT 1 FROM accounts a WHERE a.id=p.account AND a.provider=p.provider AND a.proxy_id=?)`
			args = append(args, target.ProxyID)
		}
		row, err := scanActivation(tx.QueryRowContext(ctx, query, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRefreshStale
		}
		if err != nil {
			return err
		}
		if row.State != contract.ProviderActive || row.Generation <= 0 || row.Activation != row.Live || row.Attempt != (private.Activation{}) || generation != 0 && row.Generation != generation {
			return ErrRefreshStale
		}
		// Look at the work's actual binding, never a profile that may have
		// changed since dispatch. Unknown or missing bindings block refresh.
		// A handoff depends on both the outgoing worker and its exact target
		// until the answer is delivered or the request expires unanswered.
		rows, err := tx.QueryContext(ctx, `WITH handoffs AS (
 SELECT session,generation,target FROM session_handoffs WHERE carrier='' AND (summary<>'' OR (summary IS NULL AND expires>?)))
 SELECT c.binding FROM turns t LEFT JOIN session_conversations c ON c.session=t.session AND c.turn=t.id WHERE t.ended_at IS NULL
 UNION ALL SELECT c.binding FROM agents a LEFT JOIN agent_conversations c ON c.session=a.session AND c.agent=a.id WHERE a.state='running'
 UNION ALL SELECT c.binding FROM handoffs h LEFT JOIN session_conversations c ON c.session=h.session AND c.generation=h.generation
 UNION ALL SELECT target FROM handoffs`, now.UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			// The wire fields distinguish a deliberately empty local activation
			// from a missing, null or incomplete binding.
			var binding struct {
				ConversationBinding
				Activation struct {
					Provider   *contract.AccountProvider
					Account    *contract.AccountID
					Generation *int64
				}
			}
			if json.Unmarshal(raw, &binding) != nil {
				return ErrRefreshBusy
			}
			a := binding.Activation
			if a.Provider == nil || a.Account == nil || a.Generation == nil {
				return ErrRefreshBusy
			}
			// Legacy PiG can use any proxy provider, but never Vibe's isolated
			// runtime. Only trust the harness and model committed at dispatch.
			if row.Provider == contract.ProviderVibe && binding.Harness == contract.HarnessPig && binding.Model.ID != "" &&
				(binding.Model.Provider == contract.ModelProviderAnthropic || binding.Model.Provider == contract.ModelProviderOpenAI) &&
				*a.Provider == "" && *a.Account == "" && *a.Generation == 0 {
				continue
			}
			if *a.Provider == "" || *a.Account == "" || *a.Generation <= 0 || *a.Provider == row.Provider {
				return ErrRefreshBusy
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		before = row
		if generation == 0 {
			return nil
		}
		next, err := bumpActivation(ctx, tx, true)
		if err != nil {
			return err
		}
		if next <= row.Generation {
			return ErrRefreshStale
		}
		attempt = private.Activation{Provider: row.Provider, Account: row.Account, Generation: next}
		_, err = tx.ExecContext(ctx, `UPDATE provider_activations SET state=?,target=account,attempt=?,updated_at=? WHERE provider=?`, contract.ProviderSwitching, next, now.UnixMilli(), row.Provider)
		return err
	})
	return before, attempt, err
}
