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
	Detail  string
}

// ProviderActivations is every governed provider and the installation-wide revision, read in one snapshot.
type ProviderActivations struct {
	// Revision moves on every change to any provider's row, so an admission read before a change is stale after it.
	Revision  int64
	Providers map[contract.AccountProvider]ProviderActivation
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
}

// ErrAdmissionStale refuses an admission made before some provider's activation changed. Admit again.
var ErrAdmissionStale = errors.New("provider activation changed since the admission")

// ErrSwitchLost refuses a switch step whose attempt is no longer the provider's: another run took the switch over.
var ErrSwitchLost = errors.New("the provider's switch is no longer this one")

// ProviderActivations reads every governed provider's row and the revision in one snapshot.
func (s *Store) ProviderActivations(ctx context.Context) (ProviderActivations, error) {
	out := ProviderActivations{Providers: map[contract.AccountProvider]ProviderActivation{}}
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if out.Revision, err = activationRevision(ctx, tx); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT provider,account,generation,state,target,attempt,detail FROM provider_activations ORDER BY provider")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var row ProviderActivation
		if err := rows.Scan(&row.Provider, &row.Account, &row.Generation, &row.State, &row.Attempt.Account, &row.Attempt.Generation, &row.Detail); err != nil {
			return out, err
		}
		if row.Attempt.Account != "" {
			row.Attempt.Provider = row.Provider
		}
		out.Providers[row.Provider] = row
	}
	return out, rows.Err()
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

// RecoverProviderSwitches holds every switch an engine that stopped left under way: nothing can tell how far its stop or
// start got, so the owner runs it again, which stops what it may have started.
func (s *Store) RecoverProviderSwitches(ctx context.Context, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE provider_activations SET state=?,detail=?,updated_at=? WHERE state IN (?,?)", contract.ProviderHeld, "the engine stopped during the switch; run it again to finish it", now.UnixMilli(), contract.ProviderDraining, contract.ProviderSwitching)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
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

// BeginProviderSwitch starts the owner's switch of provider to account: the provider admits no new work from here, and the
// switch draws a generation no activation has had. It returns the row as it was (none for a provider not governed yet),
// whose Attempt, if a held switch left one, the caller must make sure is stopped too, and the attempt to start.
func (s *Store) BeginProviderSwitch(ctx context.Context, provider contract.AccountProvider, account contract.AccountID, now time.Time) (before ProviderActivation, attempt private.Activation, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		before = ProviderActivation{}
		err := tx.QueryRowContext(ctx, "SELECT provider,account,generation,state,target,attempt,detail FROM provider_activations WHERE provider=?", provider).Scan(&before.Provider, &before.Account, &before.Generation, &before.State, &before.Attempt.Account, &before.Attempt.Generation, &before.Detail)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if before.Attempt.Account != "" {
			before.Attempt.Provider = provider
		}
		generation, err := bumpActivation(ctx, tx, true)
		if err != nil {
			return err
		}
		attempt = private.Activation{Provider: provider, Account: account, Generation: generation}
		_, err = tx.ExecContext(ctx, `INSERT INTO provider_activations(provider,account,generation,state,target,attempt,detail,updated_at) VALUES(?1,'',0,?2,?3,?4,'',?5)
	ON CONFLICT(provider) DO UPDATE SET state=?2,target=?3,attempt=?4,detail='',updated_at=?5`, provider, contract.ProviderDraining, account, generation, now.UnixMilli())
		return err
	})
	return before, attempt, err
}

// switchStep changes the row of attempt's provider while attempt is still its switch.
func (s *Store) switchStep(ctx context.Context, attempt private.Activation, also func(context.Context, *sql.Tx) error, query string, args ...any) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var current int64
		err := tx.QueryRowContext(ctx, "SELECT attempt FROM provider_activations WHERE provider=? AND target=?", attempt.Provider, attempt.Account).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current != attempt.Generation {
			return ErrSwitchLost
		}
		if err != nil {
			return err
		}
		if _, err := bumpActivation(ctx, tx, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
		if also != nil {
			return also(ctx, tx)
		}
		return nil
	})
}

// HoldActivation holds a provider whose runtime the engine can no longer vouch for, such as one whose conversation could not
// be confirmed retired: from here it admits and serves nothing, and the owner's next switch, to the same account or
// another, stops it, verifies it gone and starts a fresh generation. It does nothing unless activation is still the
// provider's serving one, and reports whether it held.
func (s *Store) HoldActivation(ctx context.Context, activation private.Activation, detail string, now time.Time) (held bool, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE provider_activations SET state=?,detail=?,updated_at=? WHERE provider=? AND account=? AND generation=? AND account!='' AND state IN (?,?)", contract.ProviderHeld, detail, now.UnixMilli(), activation.Provider, activation.Account, activation.Generation, contract.ProviderActive, contract.ProviderDraining)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		held = true
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
	return held, err
}

// CloseProviderRoute ends the drain: from here the provider serves no request at all, the old account's included.
func (s *Store) CloseProviderRoute(ctx context.Context, attempt private.Activation, now time.Time) error {
	return s.switchStep(ctx, attempt, nil, "UPDATE provider_activations SET state=?,updated_at=? WHERE provider=?", contract.ProviderSwitching, now.UnixMilli(), attempt.Provider)
}

// HoldProviderSwitch leaves a switch that stopped short held, with what failed for the owner. Nothing serves the provider
// until a run of the switch finishes it.
func (s *Store) HoldProviderSwitch(ctx context.Context, attempt private.Activation, detail string, now time.Time) error {
	return s.switchStep(ctx, attempt, nil, "UPDATE provider_activations SET state=?,detail=?,updated_at=? WHERE provider=?", contract.ProviderHeld, detail, now.UnixMilli(), attempt.Provider)
}

// PublishProviderActivation makes the started attempt the provider's activation and wakes the sessions that wait with work.
func (s *Store) PublishProviderActivation(ctx context.Context, attempt private.Activation, now time.Time) error {
	return s.switchStep(ctx, attempt, func(ctx context.Context, tx *sql.Tx) error {
		// The agy usage limits follow the account agy sessions use.
		if attempt.Provider == contract.ProviderAgy {
			if err := agyRow(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE agy_account SET active=? WHERE one=1", attempt.Account); err != nil {
				return err
			}
		}
		return s.wakeWaitingSessions(ctx, tx)
	},
		"UPDATE provider_activations SET account=?,generation=?,state=?,target='',attempt=0,detail='',updated_at=? WHERE provider=?", attempt.Account, attempt.Generation, contract.ProviderActive, now.UnixMilli(), attempt.Provider)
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

// ProviderWork counts the work a switch lets settle, within a bound, before it ends the old account's requests and stops the
// old runtime: the open turns of sessions, and every running agent, workflow agents included, whose provider the store does
// not know yet.
func (s *Store) ProviderWork(ctx context.Context, sessions []contract.SessionID) (n int, err error) {
	data, err := json.Marshal(sessions)
	if err != nil {
		return 0, err
	}
	err = s.read.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM turns WHERE ended_at IS NULL AND session IN (SELECT value FROM json_each(?1)))
	+ (SELECT COUNT(*) FROM agents WHERE state=?2)`, string(data), AgentRunning).Scan(&n)
	return n, err
}

// UnclosedSessions are the sessions not closed yet, with their room, name and profile: the sessions a switch may affect.
func (s *Store) UnclosedSessions(ctx context.Context) ([]Session, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (session Session, err error) {
		err = rows.Scan(&session.ID, &session.Room, &session.Name, &session.Profile)
		return
	}, "SELECT id,room,name,profile FROM sessions WHERE closed_at IS NULL ORDER BY created_at,id")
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
