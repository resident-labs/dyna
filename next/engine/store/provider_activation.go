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

// ProviderActivation is a governed provider's row: the activation the engine published, and the switch under way or held.
// A provider with no row is not governed: it still chooses among its accounts per request.
type ProviderActivation struct {
	// Activation is the published one; its Account and Generation are empty until the provider's first switch finished.
	private.Activation
	State contract.ProviderSwitchState
	// Attempt is the activation a switch is starting or left behind, with the generation the switch drew for it.
	Attempt private.Activation
	// Live is the one runtime of the provider that may be running: recorded before it is started, cleared only once its stop
	// was confirmed. A switch stops it, and nothing else, before it starts another.
	Live   private.Activation
	Detail string
}

// Serving requires the published generation to be the sole live runtime.
func (row ProviderActivation) Serving() bool {
	return row.State == contract.ProviderActive && row.Account != "" && row.Live == row.Activation && row.Attempt == (private.Activation{})
}

// Recovering identifies an interrupted replacement of the published account.
// Never infer permission to activate a first account or change accounts.
func (row ProviderActivation) Recovering() bool {
	return row.State == contract.ProviderSwitching && row.Account != "" && row.Generation > 0 &&
		row.Attempt.Account == row.Account && row.Attempt.Generation > row.Generation &&
		(row.Live == (private.Activation{}) || row.Live.Account == row.Account && row.Live.Generation >= row.Generation && row.Live.Generation <= row.Attempt.Generation)
}

// ProviderActivations is every governed provider and the installation-wide revision, read in one snapshot.
type ProviderActivations struct {
	// Revision moves on every change to any provider's row, so an admission read before a change is stale after it.
	Revision   int64
	Providers  map[contract.AccountProvider]ProviderActivation
	switchDone <-chan struct{}
}

// SwitchWait returns a wakeup for a transient hold. Any provider finishing
// its switch wakes all waiters to resolve their profiles again.
func (a ProviderActivations) SwitchWait(provider contract.AccountProvider) <-chan struct{} {
	switch a.Providers[provider].State {
	case contract.ProviderDraining, contract.ProviderSwitching:
		return a.switchDone
	}
	return nil
}

func (s *Store) finishSwitch(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := s.Write(ctx, fn); err != nil {
		return err
	}
	s.switchMu.Lock()
	if s.switchDone != nil {
		close(s.switchDone)
		s.switchDone = nil
	}
	s.switchMu.Unlock()
	return nil
}

// Admission is what the engine admitted one session's work on: the provider's activation (zero for a provider not governed
// yet), the effective model under the profile it resolved from, and the revision of the snapshot it read. Hold names what
// keeps the work waiting; an empty Hold admits it.
type Admission struct {
	Activation private.Activation
	Model      contract.ModelChoice
	Profile    contract.ProfileName
	Revision   int64
	Hold       contract.ProviderHold
	// Wait is non-nil only for a switch in progress, never a failed switch.
	Wait <-chan struct{} `json:"-"`
}

// ErrAdmissionStale refuses an admission made before some provider's activation changed. Admit again.
var ErrAdmissionStale = errors.New("provider activation changed since the admission")

// ErrSwitchLost refuses a switch step whose attempt is no longer the provider's: another run took the switch over.
var ErrSwitchLost = errors.New("the provider's switch is no longer this one")

// ErrRuntimeLive refuses to begin a switch of a held provider whose recorded runtime may still run: it must be stopped first.
var ErrRuntimeLive = errors.New("the provider's last runtime may still run; stop it first")

// ErrSwitchUnderWay refuses to begin a switch while another is draining or switching the provider.
var ErrSwitchUnderWay = errors.New("the provider's switch is under way")

const activationColumns = "provider,account,generation,state,target,attempt,live_account,live_generation,detail"

func scanActivation(row scanner) (ProviderActivation, error) {
	var a ProviderActivation
	if err := row.Scan(&a.Provider, &a.Account, &a.Generation, &a.State, &a.Attempt.Account, &a.Attempt.Generation, &a.Live.Account, &a.Live.Generation, &a.Detail); err != nil {
		return a, err
	}
	if a.Attempt.Account != "" {
		a.Attempt.Provider = a.Provider
	}
	if a.Live.Account != "" {
		a.Live.Provider = a.Provider
	}
	return a, nil
}

// ProviderActivations reads every governed provider's row and the revision in one snapshot.
func (s *Store) ProviderActivations(ctx context.Context) (ProviderActivations, error) {
	out := ProviderActivations{Providers: map[contract.AccountProvider]ProviderActivation{}}
	// Subscribe before opening the snapshot so a concurrent commit cannot
	// slip between seeing the closed route and starting to wait.
	s.switchMu.Lock()
	if s.switchDone == nil {
		s.switchDone = make(chan struct{})
	}
	out.switchDone = s.switchDone
	s.switchMu.Unlock()
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if out.Revision, err = activationRevision(ctx, tx); err != nil {
		return out, err
	}
	rows, err := queryAll(ctx, tx, scanActivation, "SELECT "+activationColumns+" FROM provider_activations ORDER BY provider")
	for _, row := range rows {
		out.Providers[row.Provider] = row
	}
	return out, err
}

func activationRevision(ctx context.Context, q sqlQuery) (int64, error) {
	var revision int64
	err := q.QueryRowContext(ctx, "SELECT revision FROM provider_activation_seq WHERE one=1").Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return revision, err
}

// CheckAdmission refuses, inside the caller's transaction, an admission whose snapshot some provider's change has outdated,
// a zero activation read just before a switch began included.
func (s *Store) CheckAdmission(ctx context.Context, tx *sql.Tx, admission Admission) error {
	revision, err := activationRevision(ctx, tx)
	if err != nil {
		return err
	}
	if revision != admission.Revision {
		return ErrAdmissionStale
	}
	return nil
}

// CheckActivation refuses, inside the caller's transaction, an activation that is no longer its provider's serving one: a
// zero activation is current only while its provider is not governed. A draining provider's is no longer current. The
// outgoing conversation of a change checks it before it is asked for anything, so an account that is switching or switched
// away is never called.
func (s *Store) CheckActivation(ctx context.Context, tx *sql.Tx, activation private.Activation) error {
	var current bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM provider_activations WHERE provider=?1 AND account=?2 AND generation=?3 AND state=?4)", activation.Provider, activation.Account, activation.Generation, contract.ProviderActive).Scan(&current)
	if err != nil {
		return err
	}
	if activation.Account == "" {
		err = tx.QueryRowContext(ctx, "SELECT NOT EXISTS (SELECT 1 FROM provider_activations WHERE provider=?)", activation.Provider).Scan(&current)
	}
	if err == nil && !current {
		err = ErrAdmissionStale
	}
	return err
}

// RecoverProviderSwitches returns interrupted same-account replacements for
// retry with the route still closed. A first activation or account change
// needs confirmation again, with the exact possibly live runtime preserved.
func (s *Store) RecoverProviderSwitches(ctx context.Context, now time.Time) ([]private.Activation, error) {
	var retry []private.Activation
	err := s.finishSwitch(ctx, func(tx *sql.Tx) error {
		rows, err := queryAll(ctx, tx, scanActivation, "SELECT "+activationColumns+" FROM provider_activations WHERE state IN (?,?)", contract.ProviderDraining, contract.ProviderSwitching)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Recovering() {
				retry = append(retry, row.Activation)
				continue
			}
			if _, err := tx.ExecContext(ctx, "UPDATE provider_activations SET state=?,detail=?,updated_at=? WHERE provider=?", contract.ProviderHeld, "the engine stopped during the switch; run it again to finish it", now.UnixMilli(), row.Provider); err != nil {
				return err
			}
			if err := s.notifyQuotaSwitchHeld(ctx, tx, row.Attempt, now); err != nil {
				return err
			}
		}
		if len(retry) != len(rows) {
			_, err = bumpActivation(ctx, tx, false)
		}
		return err
	})
	return retry, err
}

// bumpActivation moves the revision, and draws a new generation when draw is set, which it returns.
func bumpActivation(ctx context.Context, tx *sql.Tx, draw bool) (int64, error) {
	step := 0
	if draw {
		step = 1
	}
	var generation int64
	err := tx.QueryRowContext(ctx, "INSERT INTO provider_activation_seq(one,generation,revision) VALUES(1,?1,1) ON CONFLICT(one) DO UPDATE SET generation=generation+?1,revision=revision+1 RETURNING generation", step).Scan(&generation)
	return generation, err
}

// A first activation closes the in-box model route immediately. No running
// legacy turn has a bound activation on which it could finish draining.
var ErrLegacyWork = errors.New("legacy work still needs this provider; let its turns, requests and workflows finish before first activation")

// LegacyRoutes describes the models a provider could serve before its first
// activation. The caller holds the profile view through commit. Unknown models
// and profiles cannot establish that a turn or workflow is unaffected.
type LegacyRoutes struct {
	ExpectedProxyID string          // A waiting request must still be a first activation of this exact binding.
	Models          map[string]bool // listed model → provider is among its possible routes
	ProfileAffected func(contract.ProfileName) bool
}

// Affects includes models not in the catalog, whose route is unknown.
func (l LegacyRoutes) Affects(id string) bool {
	affected, known := l.Models[id]
	return !known || affected
}

// CheckLegacyWork is a read-only hint. Begin repeats it in the writer.
func (s *Store) CheckLegacyWork(ctx context.Context, routes LegacyRoutes) error {
	return routes.check(ctx, s.Read())
}

func (l LegacyRoutes) check(ctx context.Context, tx sqlQuery) error {
	// Old agent records have no reliable dispatch model, so they cannot move mid-run.
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE state=?)`, AgentRunning).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return ErrLegacyWork
	}
	models, err := listIDs[string](ctx, tx, `SELECT DISTINCT dispatched_model FROM turns WHERE ended_at IS NULL AND harness IN ('','pig')`)
	if err != nil {
		return err
	}
	for _, id := range models {
		if l.Affects(id) {
			return ErrLegacyWork
		}
	}
	// A profile may have changed during a turn. Check it as well as the
	// dispatched model. Even an idle inbox can receive work without a new turn.
	profiles, err := listIDs[contract.ProfileName](ctx, tx, `SELECT s.profile FROM sessions s JOIN turns t ON t.session=s.id WHERE t.ended_at IS NULL
 UNION SELECT s.profile FROM sessions s JOIN wf_runs r ON r.session=s.id WHERE r.state IN ('running','idle')
 UNION SELECT p.value FROM wf_runs r,json_each(r.profiles) p WHERE r.state IN ('running','idle')`)
	if err != nil {
		return err
	}
	for _, name := range profiles {
		if l.ProfileAffected == nil || l.ProfileAffected(name) {
			return ErrLegacyWork
		}
	}
	return nil
}

// BeginProviderSwitch starts the owner's switch of provider to account and draws a generation no activation has had. It
// returns the row as it was (none for a provider not governed yet) and the attempt to start. From an active provider, or
// one not governed yet, the switch drains: the provider admits no new work, and work already running on its account goes on
// for a bound. A held provider's account is not trusted to serve again, so its switch starts with the route closed; and while
// a runtime it recorded may still run, the switch does not begin at all: the caller stops that runtime first.
func (s *Store) BeginProviderSwitch(ctx context.Context, legacy LegacyRoutes, provider contract.AccountProvider, account contract.AccountID, now time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	return s.beginProviderSwitch(ctx, legacy, provider, account, now, nil, time.Time{})
}

// BeginQuotaSwitch may only replace the active generation that reported
// exhaustion. It cannot activate a provider, recover a hold or undo a switch.
func (s *Store) BeginQuotaSwitch(ctx context.Context, current private.Activation, target contract.AccountID, deniedAt, now time.Time) (ProviderActivation, private.Activation, error) {
	return s.beginProviderSwitch(ctx, LegacyRoutes{}, current.Provider, target, now, &current, deniedAt)
}

// BeginLostRuntimeSwitch replaces a lost generation or takes over its interrupted
// replacement. Reserve a fresh attempt without losing the identity to stop.
func (s *Store) BeginLostRuntimeSwitch(ctx context.Context, lost private.Activation, now time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		row, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", lost.Provider))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAdmissionStale
		}
		if err != nil {
			return err
		}
		if row.Activation != lost || !(row.Serving() || row.Recovering()) {
			return ErrAdmissionStale
		}
		before = row
		generation, err := bumpActivation(ctx, tx, true)
		if err != nil {
			return err
		}
		attempt = private.Activation{Provider: lost.Provider, Account: lost.Account, Generation: generation}
		_, err = tx.ExecContext(ctx, `UPDATE provider_activations SET state=?,target=?,attempt=?,detail='',updated_at=? WHERE provider=? AND account=? AND generation=? AND state=?`,
			contract.ProviderSwitching, lost.Account, generation, now.UnixMilli(), lost.Provider, lost.Account, lost.Generation, row.State)
		return err
	})
	return before, attempt, err
}

func (s *Store) beginProviderSwitch(ctx context.Context, legacy LegacyRoutes, provider contract.AccountProvider, account contract.AccountID, now time.Time, exhausted *private.Activation, deniedAt time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		row, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", provider))
		if errors.Is(err, sql.ErrNoRows) {
			row, err = ProviderActivation{}, nil
		}
		if err != nil {
			return err
		}
		if exhausted != nil && (row.State != contract.ProviderActive || row.Activation != *exhausted) {
			return ErrAdmissionStale
		}
		var quotaRoom sql.NullString
		if exhausted != nil && (provider == contract.ProviderAgy || provider == contract.ProviderVibe) {
			// The switch takes over from the waiting notice, even if the room
			// already received it. Keep the room on this exact attempt.
			err := tx.QueryRowContext(ctx, `UPDATE agy_limits SET notice_sent=1 WHERE account=?1 AND until>?3 AND denied_at=?4
 AND NOT EXISTS(SELECT 1 FROM agy_limits WHERE account=?2 AND until>?3) RETURNING notice_room`, exhausted.Account, account, now.UnixMilli(), millis(deniedAt)).Scan(&quotaRoom)
			if err == sql.ErrNoRows {
				return ErrAdmissionStale
			}
			if err != nil {
				return err
			}
		}
		if legacy.ExpectedProxyID != "" {
			if row.Provider != "" {
				return ErrSwitchUnderWay
			}
			var matches bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE id=? AND provider=? AND proxy_id=?)`, account, provider, legacy.ExpectedProxyID).Scan(&matches); err != nil {
				return err
			}
			if !matches {
				return ErrNotFound
			}
		}
		before = row
		state := contract.ProviderDraining
		switch {
		case row.Provider == "" && provider != contract.ProviderAgy && provider != contract.ProviderVibe:
			if err := legacy.check(ctx, tx); err != nil {
				return err
			}
		case row.Provider == "" || row.State == contract.ProviderActive:
		case row.State == contract.ProviderHeld:
			pending, err := refreshPending(ctx, tx, row.Activation)
			if err != nil {
				return err
			}
			if !pending && row.Live.Account != "" {
				return ErrRuntimeLive
			}
			if pending && account != row.Account {
				if err := finishRefresh(ctx, tx, row.Generation); err != nil {
					return err
				}
			}
			state = contract.ProviderSwitching
		default:
			return ErrSwitchUnderWay
		}
		generation, err := bumpActivation(ctx, tx, true)
		if err != nil {
			return err
		}
		attempt = private.Activation{Provider: provider, Account: account, Generation: generation}
		_, err = tx.ExecContext(ctx, `INSERT INTO provider_activations(provider,account,generation,state,target,attempt,live_account,live_generation,detail,updated_at) VALUES(?1,'',0,?2,?3,?4,'',0,'',?5)
	ON CONFLICT(provider) DO UPDATE SET state=?2,target=?3,attempt=?4,detail='',updated_at=?5,quota_room=?6`, provider, state, account, generation, now.UnixMilli(), quotaRoom)
		return err
	})
	return before, attempt, err
}

// switchStep changes the row of attempt's provider while attempt is still its switch and the row is as from says.
func switchStep(ctx context.Context, tx *sql.Tx, attempt private.Activation, from, set string, args ...any) error {
	result, err := tx.ExecContext(ctx, "UPDATE provider_activations SET "+set+" WHERE provider=:provider AND target=:target AND attempt=:attempt AND "+from,
		append(args, sql.Named("provider", attempt.Provider), sql.Named("target", attempt.Account), sql.Named("attempt", attempt.Generation))...)
	if err := noRows(result, err, ErrSwitchLost); err != nil {
		return err
	}
	_, err = bumpActivation(ctx, tx, false)
	return err
}

// CloseProviderRoute ends the drain: from here the provider serves no request at all, the old account's included.
func (s *Store) CloseProviderRoute(ctx context.Context, attempt private.Activation, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		return switchStep(ctx, tx, attempt, "state=:draining", "state=:switching,updated_at=:now",
			sql.Named("draining", contract.ProviderDraining), sql.Named("switching", contract.ProviderSwitching), sql.Named("now", now.UnixMilli()))
	})
}

// ProviderRuntimeStopped records that the provider's live runtime was confirmed stopped, while the provider serves nothing.
func (s *Store) ProviderRuntimeStopped(ctx context.Context, live private.Activation, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE provider_activations SET live_account='',live_generation=0,updated_at=? WHERE provider=? AND live_account=? AND live_generation=? AND live_account!='' AND state IN (?,?)",
			now.UnixMilli(), live.Provider, live.Account, live.Generation, contract.ProviderHeld, contract.ProviderSwitching)
		if err := noRows(result, err, ErrSwitchLost); err != nil {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
}

// ProviderRuntimeStarting records attempt as the provider's live runtime before it is started, once no other may run.
func (s *Store) ProviderRuntimeStarting(ctx context.Context, attempt private.Activation, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		return switchStep(ctx, tx, attempt, "state=:switching AND live_account=''", "live_account=:target,live_generation=:attempt,updated_at=:now",
			sql.Named("switching", contract.ProviderSwitching), sql.Named("now", now.UnixMilli()))
	})
}

// HoldProviderSwitch leaves a switch that stopped short held, with what failed for the owner, and the live runtime as it was
// recorded. Nothing serves the provider until a run of the switch finishes it.
func (s *Store) HoldProviderSwitch(ctx context.Context, attempt private.Activation, detail string, now time.Time) error {
	return s.finishSwitch(ctx, func(tx *sql.Tx) error {
		if err := switchStep(ctx, tx, attempt, "state IN (:draining,:switching)", "state=:held,detail=:detail,updated_at=:now",
			sql.Named("draining", contract.ProviderDraining), sql.Named("switching", contract.ProviderSwitching), sql.Named("held", contract.ProviderHeld), sql.Named("detail", detail), sql.Named("now", now.UnixMilli())); err != nil {
			return err
		}
		return s.notifyQuotaSwitchHeld(ctx, tx, attempt, now)
	})
}

// PublishProviderActivation makes the started attempt the provider's activation and wakes the sessions that wait with work.
func (s *Store) PublishProviderActivation(ctx context.Context, attempt private.Activation, now time.Time) error {
	return s.PublishProviderReplacement(ctx, attempt, nil, now)
}

// PublishProviderReplacement publishes a restored transfer and its new route
// in the same commit. Never finish a pending refresh by ordinary activation.
func (s *Store) PublishProviderReplacement(ctx context.Context, attempt private.Activation, transfer *RefreshTransfer, now time.Time) error {
	return s.finishSwitch(ctx, func(tx *sql.Tx) error {
		var previous int64
		var old contract.AccountID
		if err := tx.QueryRowContext(ctx, `SELECT generation,account FROM provider_activations WHERE provider=? AND account<>''`, attempt.Provider).Scan(&previous, &old); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		sameAccount := old == attempt.Account
		if sameAccount {
			source := private.Activation{Provider: attempt.Provider, Account: attempt.Account, Generation: previous}
			pending, err := refreshPending(ctx, tx, source)
			if err != nil {
				return err
			}
			if pending != (transfer != nil) || transfer != nil && transfer.Source != source {
				return ErrSwitchLost
			}
		} else if transfer != nil {
			return ErrSwitchLost
		}
		if err := switchStep(ctx, tx, attempt, "state=:switching AND live_account=:target AND live_generation=:attempt",
			"account=:target,generation=:attempt,state=:active,target='',attempt=0,detail='',updated_at=:now,quota_room=NULL",
			sql.Named("switching", contract.ProviderSwitching), sql.Named("active", contract.ProviderActive), sql.Named("now", now.UnixMilli())); err != nil {
			return err
		}
		if transfer != nil {
			if err := transfer.publish(ctx, tx, attempt); err != nil {
				return err
			}
		}
		if attempt.Provider == contract.ProviderAgy || attempt.Provider == contract.ProviderVibe {
			if old != "" && !sameAccount {
				if _, err := tx.ExecContext(ctx, "UPDATE agy_limits SET notice_room=NULL WHERE account=?", old); err != nil {
					return err
				}
			}
			// A→B→A never erases A's limit. Move parked inputs to the
			// new generation even if its own account is still waiting.
			if previous > 0 {
				if _, err := tx.ExecContext(ctx, "UPDATE model_retry_inputs SET activation=? WHERE agy=1 AND activation=?", attempt.Generation, previous); err != nil {
					return err
				}
			}
			limited, err := acpLimited(ctx, tx, attempt, now)
			if err != nil {
				return err
			}
			if !limited {
				if err := releaseACPRetries(ctx, tx, attempt, now); err != nil {
					return err
				}
			}
		} else if previous > 0 && sameAccount {
			// The account's deadline still applies. A later account switch or
			// resume must still be able to find this generation's retries.
			if _, err := tx.ExecContext(ctx, `UPDATE model_retry_inputs SET activation=? WHERE agy=0 AND activation=?`, attempt.Generation, previous); err != nil {
				return err
			}
		} else if previous > 0 {
			if err := releaseModelRetries(ctx, tx, now, false, &previous); err != nil {
				return err
			}
		}
		return s.wakeWaitingSessions(ctx, tx)
	})
}

// WakeWaitingSessions queues a dispatch for every open session with work waiting, as the end of a switch does.
func (s *Store) WakeWaitingSessions(ctx context.Context) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return s.wakeWaitingSessions(ctx, tx) })
}

// wakeWaitingSessions queues a dispatch for every open session with a waking input or a model retry waiting, for the streams
// that are connected, when a provider's switch ends. A session whose provider did not change takes nothing new from it.
func (s *Store) wakeWaitingSessions(ctx context.Context, tx *sql.Tx) error {
	ids, err := queryAll(ctx, tx, func(rows scanner) (id contract.SessionID, err error) {
		err = rows.Scan(&id)
		return
	}, `SELECT s.id FROM sessions s WHERE s.state='open' AND s.closed_at IS NULL AND (s.model_retry_at>0 OR EXISTS (SELECT 1 FROM deliveries d WHERE d.to_kind='session' AND d.to_id=s.id AND d.state='pending' AND d.wake=1))`)
	s.wakePending = append(s.wakePending, ids...)
	return err
}

// Use the exact dispatch, not the current profile or the providers a workflow
// might use. A registered agent waiting for a slot is already marked running.
// Only a granted node with no dispatch, transcript or binding is known idle.
const runningBindings = `SELECT c.binding FROM turns t LEFT JOIN session_conversations c ON c.session=t.session AND c.turn=t.id WHERE t.ended_at IS NULL
 UNION ALL SELECT c.binding FROM agents a LEFT JOIN agent_conversations c ON c.session=a.session AND c.agent=a.id
 WHERE a.state='running' AND (c.agent IS NOT NULL OR a.dispatch_digest IS NOT NULL OR a.transcript<>''
 OR NOT EXISTS (SELECT 1 FROM agent_grants g WHERE g.agent=a.id))`

// matchWorkProvider distinguishes work bound to this provider from work whose
// route is unknown. Both must settle before the provider can stop safely.
func matchWorkProvider(raw []byte, provider contract.AccountProvider) (bound, unknown bool) {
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
	a := &binding.Activation
	if json.Unmarshal(raw, &binding) != nil || a.Provider == nil || a.Account == nil || a.Generation == nil {
		return false, true
	}
	// Legacy PiG can use any proxy provider, but never an isolated ACP
	// runtime. Only trust the harness and model committed at dispatch.
	if (provider == contract.ProviderVibe || provider == contract.ProviderAgy) && binding.Harness == contract.HarnessPig && binding.Model.ID != "" &&
		(binding.Model.Provider == contract.ModelProviderAnthropic || binding.Model.Provider == contract.ModelProviderOpenAI) &&
		*a.Provider == "" && *a.Account == "" && *a.Generation == 0 {
		return false, false
	}
	return *a.Provider == provider, *a.Provider == "" || *a.Account == "" || *a.Generation <= 0
}

// ProviderWork counts open turns and started agents that may use provider.
func (s *Store) ProviderWork(ctx context.Context, provider contract.AccountProvider) (int, error) {
	rows, err := s.read.QueryContext(ctx, runningBindings)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		if bound, unknown := matchWorkProvider(raw, provider); bound || unknown {
			n++
		}
	}
	return n, rows.Err()
}

// UnclosedSessions are the sessions not closed yet, with their room, name, profile and whether each is root: the sessions a
// switch may affect.
func (s *Store) UnclosedSessions(ctx context.Context) ([]Session, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (session Session, err error) {
		err = rows.Scan(&session.ID, &session.Room, &session.Name, &session.Profile, &session.Root)
		return
	}, "SELECT id,room,name,profile,parent IS NULL FROM sessions WHERE closed_at IS NULL ORDER BY created_at,id")
}

// LegacyBoxSessions are the open sessions whose box is laid out for the legacy harness: an agent harness in the box, or no
// workspace that takes conversations. Governed work never runs there; it waits until the box is replaced compute-only.
func (s *Store) LegacyBoxSessions(ctx context.Context) ([]contract.SessionID, error) {
	return listIDs[contract.SessionID](ctx, s.Read(), `SELECT s.id FROM sessions s JOIN boxes b ON b.session=s.id LEFT JOIN box_workspaces w ON w.box=b.id
	WHERE s.closed_at IS NULL AND b.state!=? AND NOT (coalesce(w.conversations,0)=1 AND b.harness='') ORDER BY s.id`, contract.BoxDeleted)
}

// ActivationServes says whether a conversation bound to activation may still act: its provider's row has exactly that
// activation, serving or draining. A draining provider lets work already running finish; new work it no longer admits.
// A zero activation never serves: only a conversation bound to a governed provider's activation asks.
func (s *Store) ActivationServes(ctx context.Context, activation private.Activation) (bool, error) {
	return activationServes(ctx, s.read, activation)
}

// ActivationServesTx is ActivationServes inside the caller's transaction, for a replay that must not go out on a held
// activation.
func (s *Store) ActivationServesTx(ctx context.Context, tx *sql.Tx, activation private.Activation) (bool, error) {
	return activationServes(ctx, tx, activation)
}

func activationServes(ctx context.Context, q sqlQuery, activation private.Activation) (bool, error) {
	if activation.Account == "" {
		return false, nil
	}
	var serves bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM provider_activations WHERE provider=?1 AND account=?2 AND generation=?3 AND state IN (?4,?5))", activation.Provider, activation.Account, activation.Generation, contract.ProviderActive, contract.ProviderDraining).Scan(&serves)
	return serves, err
}
