package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

var (
	ErrRefreshTruncated = errors.New("a native conversation file is shorter than its acknowledged transcript")
	ErrRefreshHandoff   = errors.New("a private handoff summary is waiting for its next turn. Retry after that turn starts")
	ErrRefreshBusy      = errors.New("provider has outstanding work or work whose provider is unknown")
	ErrRefreshStale     = errors.New("the account and generation must match the active published runtime; preview again")
)

// DeferRefreshDispatch fences only new work against one published generation.
// Take the same lock as the dispatch transactions, never while waiting for idle.
func (s *Store) DeferRefreshDispatch(source private.Activation) (release func()) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	if s.draining || s.refreshWait[source] != nil {
		return nil
	}
	if s.refreshWait == nil {
		s.refreshWait = make(map[private.Activation]chan struct{})
	}
	s.refreshWait[source] = make(chan struct{})
	return func() {
		s.dispatchMu.Lock()
		close(s.refreshWait[source])
		delete(s.refreshWait, source)
		s.dispatchMu.Unlock()
	}
}

// RefreshPlan records the last dispatch of every claim as well as its owner.
// A turn could start and settle on the same worker during the host preflight.
type RefreshPlan struct {
	Workers []private.RefreshWorker
	turns   []string
	Present []private.RefreshWorker
}

// CheckRefreshOffsets uses the same generation-specific path as TranscriptAppend.
// An unacknowledged tail is valid: strict resume will sync it on the next link.
func (s *Store) CheckRefreshOffsets(ctx context.Context, plan *RefreshPlan) error {
	return plan.checkOffsets(ctx, s.Read())
}

func (p *RefreshPlan) checkOffsets(ctx context.Context, q sqlQuery) error {
	for _, w := range p.Present {
		path := filepath.Join(private.TranscriptDir(w.Agent, w.Generation), w.Native.Path)
		acked, err := transcriptOffset(ctx, q, w.Session, path)
		if err != nil {
			return err
		}
		if acked < 0 || acked > w.Native.Bytes {
			return ErrRefreshTruncated
		}
	}
	return nil
}

// RefreshSource reads the published generation without inspecting workers.
// It uses the same account and credential identity checks as the final write.
func (s *Store) RefreshSource(ctx context.Context, target private.AccountBinding) (private.Activation, error) {
	row, err := refreshActivation(ctx, s.Read(), target)
	if err == nil && !row.Serving() {
		err = ErrRefreshStale
	}
	return row.Activation, err
}

func refreshActivation(ctx context.Context, q sqlQuery, target private.AccountBinding) (ProviderActivation, error) {
	query := `SELECT ` + activationColumns + ` FROM provider_activations p WHERE provider=? AND account=?`
	args := []any{target.Account.Provider, target.Account.ID}
	switch target.Account.Provider {
	case contract.ProviderAgy:
		query += ` AND EXISTS (SELECT 1 FROM agy_accounts WHERE id=p.account)`
	case contract.ProviderVibe:
		query += ` AND EXISTS (SELECT 1 FROM vibe_accounts WHERE id=p.account)`
	default:
		query += ` AND EXISTS (SELECT 1 FROM accounts a WHERE a.id=p.account AND a.provider=p.provider AND a.proxy_id=?)`
		args = append(args, target.ProxyID)
	}
	row, err := scanActivation(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) || err == nil && row.Generation <= 0 {
		return row, ErrRefreshStale
	}
	return row, err
}

// CheckRefreshWork is a read-only hint. BeginProviderRefresh repeats the check
// under the writer before any runtime inspection and again at commit.
func (s *Store) CheckRefreshWork(ctx context.Context, provider contract.AccountProvider, now time.Time) error {
	return checkRefreshWork(ctx, s.Read(), provider, now)
}

func checkRefreshWork(ctx context.Context, q sqlQuery, provider contract.AccountProvider, now time.Time) error {
	// Look at the work's actual binding, never a profile that may have
	// changed since dispatch. Unknown or missing bindings block refresh
	// unless the agent is still waiting for dispatch. CheckAdmission fences
	// that dispatch against the revision bump in this transaction.
	// A handoff depends on both the outgoing worker and its exact target
	// until the answer is delivered or the request expires unanswered.
	// Check saved answers first: waiting behind another busy turn would
	// prevent the destination from claiming its summary.
	rows, err := q.QueryContext(ctx, `WITH handoffs AS (
 SELECT session,generation,target,summary IS NOT NULL AS answered FROM session_handoffs WHERE carrier='' AND (summary<>'' OR (summary IS NULL AND expires>?)))
 SELECT c.binding,0 AS answered FROM turns t LEFT JOIN session_conversations c ON c.session=t.session AND c.turn=t.id WHERE t.ended_at IS NULL
 UNION ALL SELECT c.binding,0 FROM agents a LEFT JOIN agent_conversations c ON c.session=a.session AND c.agent=a.id WHERE a.state='running' AND `+agentMayHaveStarted+`
 UNION ALL SELECT c.binding,h.answered FROM handoffs h LEFT JOIN session_conversations c ON c.session=h.session AND c.generation=h.generation
 UNION ALL SELECT target,answered FROM handoffs ORDER BY answered DESC`, now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var answered bool
		if err := rows.Scan(&raw, &answered); err != nil {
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
		// Legacy PiG can use any proxy provider, but never an isolated ACP
		// runtime. Only trust the harness and model committed at dispatch.
		if (provider == contract.ProviderVibe || provider == contract.ProviderAgy) && binding.Harness == contract.HarnessPig && binding.Model.ID != "" &&
			(binding.Model.Provider == contract.ModelProviderAnthropic || binding.Model.Provider == contract.ModelProviderOpenAI) &&
			*a.Provider == "" && *a.Account == "" && *a.Generation == 0 {
			continue
		}
		if answered && *a.Provider == provider {
			return ErrRefreshHandoff
		}
		if *a.Provider == "" || *a.Account == "" || *a.Generation <= 0 || *a.Provider == provider {
			return ErrRefreshBusy
		}
	}
	return rows.Err()
}

// BeginProviderRefresh closes the route without a drain. A zero generation
// previews the same checks but reserves nothing. The caller fences model
// requests while the writer fences dispatch, including turns not yet admitted
// by a worker. The revision change invalidates every pre-refresh admission.
func (s *Store) BeginProviderRefresh(ctx context.Context, target private.AccountBinding, generation int64, plan *RefreshPlan, now time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	if !s.dispatchMu.TryRLock() {
		return before, attempt, ErrRefreshBusy
	}
	defer s.dispatchMu.RUnlock()
	if s.draining {
		return before, attempt, context.Canceled
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		row, err := refreshActivation(ctx, tx, target)
		if err != nil {
			return err
		}
		if generation != 0 && row.Generation != generation {
			return ErrRefreshStale
		}
		// Only explicit recreation can abandon a failed refresh. Other holds
		// and interrupted replacements still have their own recovery paths.
		if !row.Serving() {
			if plan != nil || row.State != contract.ProviderHeld || row.Attempt.Account != row.Account {
				return ErrRefreshStale
			}
			pending, err := refreshPending(ctx, tx, row.Activation)
			if err != nil {
				return err
			}
			if !pending {
				return ErrRefreshStale
			}
		}
		if err := checkRefreshWork(ctx, tx, row.Provider, now); err != nil {
			return err
		}
		before = row
		if plan != nil {
			current, err := refreshClaims(ctx, tx, row.Activation)
			if err != nil {
				return err
			}
			if generation == 0 {
				*plan = current
				return nil
			}
			if !slices.Equal(plan.Workers, current.Workers) || !slices.Equal(plan.turns, current.turns) {
				return ErrRefreshStale
			}
			if err := plan.checkOffsets(ctx, tx); err != nil {
				return err
			}
			workers, err := json.Marshal(plan.Present)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_refreshes(generation,provider,account,workers) VALUES(?,?,?,?)`, row.Generation, row.Provider, row.Account, workers); err != nil {
				return err
			}
		} else if generation != 0 && row.State == contract.ProviderHeld {
			if err := finishRefresh(ctx, tx, row.Generation); err != nil {
				return err
			}
		}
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

// Never discover a worker by scanning host files. Only a claim that still
// owns its exact session or persistent workflow binding can cross a refresh.
func refreshClaims(ctx context.Context, q sqlQuery, source private.Activation) (RefreshPlan, error) {
	var plan RefreshPlan
	rows, err := q.QueryContext(ctx, `SELECT r.session,r.agent,r.generation,coalesce(c.turn,a.agent),coalesce(c.binding,a.binding)
 FROM runtime_workers r JOIN sessions s ON s.id=r.session AND s.state='open' AND s.closed_at IS NULL
 LEFT JOIN session_conversations c ON r.agent='' AND c.session=r.session AND c.generation=r.generation AND s.cleared_at=0
 LEFT JOIN agent_conversations a ON r.agent GLOB 'wf-*' AND a.session=r.session AND a.name=r.agent AND a.generation=r.generation AND a.provider=r.provider
 WHERE r.provider=? AND r.account=? AND r.activation=? AND r.generation<>'' AND (c.session IS NOT NULL OR a.session IS NOT NULL)
 ORDER BY r.session,r.agent`, source.Provider, source.Account, source.Generation)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	for rows.Next() {
		var worker private.RefreshWorker
		var turn string
		var raw []byte
		if err := rows.Scan(&worker.Session, &worker.Agent, &worker.Generation, &turn, &raw); err != nil {
			return plan, err
		}
		var binding ConversationBinding
		if err := json.Unmarshal(raw, &binding); err != nil {
			return plan, err
		}
		if binding.Activation != source {
			return plan, ErrRefreshStale
		}
		worker.Harness, worker.Provider, worker.Model = binding.Harness, binding.Model.Provider, binding.Model.ID
		plan.Workers = append(plan.Workers, worker)
		plan.turns = append(plan.turns, turn)
	}
	return plan, rows.Err()
}

func (s *Store) RefreshPending(ctx context.Context, source private.Activation) (bool, error) {
	return refreshPending(ctx, s.Read(), source)
}

func refreshPending(ctx context.Context, q sqlQuery, source private.Activation) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_refreshes WHERE generation=? AND provider=? AND account=? AND workers IS NOT NULL)`, source.Generation, source.Provider, source.Account).Scan(&pending)
	return pending, err
}

// RefreshTransfer is non-nil even when no workers survived. Recovery must
// still distinguish this switch from a lost runtime or a recreation.
type RefreshTransfer struct {
	Source  private.Activation
	Workers []private.RefreshWorker
}

// RefreshTransfer can shrink after a clear, close, or workflow deletion, but
// cannot add a worker the host didn't verify before admission closed.
func (s *Store) RefreshTransfer(ctx context.Context, source private.Activation) (*RefreshTransfer, error) {
	var raw []byte
	err := s.Read().QueryRowContext(ctx, `SELECT workers FROM provider_refreshes WHERE generation=? AND provider=? AND account=? AND workers IS NOT NULL`, source.Generation, source.Provider, source.Account).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	transfer := &RefreshTransfer{Source: source}
	if err := json.Unmarshal(raw, &transfer.Workers); err != nil {
		return nil, err
	}
	current, err := refreshClaims(ctx, s.Read(), source)
	if err != nil {
		return nil, err
	}
	live := make(map[private.RefreshOwner]bool, len(current.Workers))
	for _, worker := range current.Workers {
		live[worker.RefreshOwner] = true
	}
	transfer.Workers = slices.DeleteFunc(transfer.Workers, func(w private.RefreshWorker) bool { return !live[w.RefreshOwner] })
	return transfer, nil
}

// Rebind only workers actually installed by the successor. If an owner went
// away during launch, move its claim too, so retirement finds the new HOME.
// Never insert a conversation. Its generation, workspace and native delivery
// ledger remain the same, only the authority to use them changes.
func (r *RefreshTransfer) publish(ctx context.Context, tx *sql.Tx, attempt private.Activation) error {
	current, err := refreshClaims(ctx, tx, r.Source)
	if err != nil {
		return err
	}
	live := make(map[private.RefreshOwner]bool, len(current.Workers))
	for _, worker := range current.Workers {
		live[worker.RefreshOwner] = true
	}
	for _, w := range r.Workers {
		if live[w.RefreshOwner] {
			const set = ` SET binding=CAST(json_set(CAST(binding AS TEXT),'$.Activation.Generation',?1) AS BLOB) WHERE session=?2 AND generation=?3`
			var result sql.Result
			if w.Agent == "" {
				result, err = tx.ExecContext(ctx, `UPDATE session_conversations`+set, attempt.Generation, w.Session, w.Generation)
			} else {
				result, err = tx.ExecContext(ctx, `UPDATE agent_conversations`+set+` AND name=?4`, attempt.Generation, w.Session, w.Generation, w.Agent)
			}
			if err := noRows(result, err, ErrRefreshStale); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE runtime_workers SET activation=? WHERE session=? AND agent=? AND generation=? AND activation=?`, attempt.Generation, w.Session, w.Agent, w.Generation, r.Source.Generation)
		if err := noRows(result, err, ErrRefreshStale); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runtime_checkpoints SET target=? WHERE target=?`, attempt.Generation, r.Source.Generation); err != nil {
		return err
	}
	return finishRefresh(ctx, tx, r.Source.Generation)
}

// A NULL manifest is a cleanup receipt, never permission to import state.
func finishRefresh(ctx context.Context, tx *sql.Tx, generation int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE provider_refreshes SET workers=NULL WHERE generation=?`, generation)
	return err
}

// A destructive replacement can be interrupted before stopping the source.
// Even an abandoned source must not be cleaned while it might still be live.
func (s *Store) FinishedRefreshes(ctx context.Context) ([]private.Activation, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (a private.Activation, err error) {
		err = row.Scan(&a.Provider, &a.Account, &a.Generation)
		return
	}, `SELECT provider,account,generation FROM provider_refreshes r WHERE workers IS NULL AND NOT EXISTS(SELECT 1 FROM provider_activations p WHERE p.live_generation=r.generation)`)
}

func (s *Store) ForgetRefresh(ctx context.Context, source private.Activation) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM provider_refreshes WHERE generation=? AND workers IS NULL`, source.Generation)
		return err
	})
}
