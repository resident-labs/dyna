package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// The original agy_limits table holds both ACP providers' account gates.
// IDs are provider-specific. Keep the later reset and notify once per hold.
func (s *Store) limitACP(ctx context.Context, tx *sql.Tx, event contract.Event, seconds int64) (private.Activation, error) {
	until := event.Time.Add(time.Duration(seconds) * time.Second)
	ended := event.Body.(contract.TurnEnded)
	served, err := sessionConversation(ctx, tx, ended.Session)
	a := served.Activation
	if err != nil && err != sql.ErrNoRows {
		return a, err
	}
	if served.Turn != ended.Turn || a.Provider != contract.ProviderAgy && a.Provider != contract.ProviderVibe {
		// Only legacy Antigravity boxes can report a reset without a binding.
		a = private.Activation{Provider: contract.ProviderAgy}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF((SELECT active FROM agy_account),''),'main')`).Scan(&a.Account); err != nil {
			return a, err
		}
	}
	account := a.Account
	var previous int64
	err = tx.QueryRowContext(ctx, "SELECT until FROM agy_limits WHERE account=?", account).Scan(&previous)
	if err != nil && err != sql.ErrNoRows {
		return a, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO agy_limits(account,until) VALUES(?,?) ON CONFLICT(account) DO UPDATE SET until=MAX(until,excluded.until)", account, until.UnixMilli()); err != nil {
		return a, err
	}
	if previous > event.Time.UnixMilli() {
		return a, nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return a, err
	}
	format := "15:04"
	if until.UTC().Format("2006-01-02") != event.Time.UTC().Format("2006-01-02") {
		format = "Jan 2, 15:04"
	}
	name := "Antigravity"
	if a.Provider == contract.ProviderVibe {
		name = "Vibe"
	}
	notice := contract.NoticePosted{Text: fmt.Sprintf("%s quota reached. This account resets at %s UTC. Work can resume sooner on another eligible account.", name, until.UTC().Format(format))}
	_, err = s.AppendEvent(tx, contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(id[:])), Room: event.Room, Time: event.Time, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: notice})
	return a, err
}

// After a reset, recheck pending work on connected sessions. The normal
// stopped-box sweep handles the rest and keeps the paused-room rule.
func (s *Store) releaseACPLimits(ctx context.Context, now time.Time) error {
	var due bool
	if err := s.Read().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_limits WHERE until<=?)", now.UnixMilli()).Scan(&due); err != nil || !due {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM agy_limits WHERE until<=?", now.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return s.wakeWaitingSessions(ctx, tx)
	})
}

// ACPLimits returns every ACP account whose remembered usage limit has not yet passed.
func (s *Store) ACPLimits(ctx context.Context, now time.Time) (map[contract.AccountID]time.Time, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT account,until FROM agy_limits WHERE until>?", now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limits := make(map[contract.AccountID]time.Time)
	for rows.Next() {
		var account contract.AccountID
		var until int64
		if err := rows.Scan(&account, &until); err != nil {
			return nil, err
		}
		limits[account] = time.UnixMilli(until).UTC()
	}
	return limits, rows.Err()
}

// ClearACPLimit releases waiting work only for the currently serving account.
// If a switch is underway its publication will check the new account's quota.
func (s *Store) ClearACPLimit(ctx context.Context, id contract.AccountID, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		row, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE account=? AND provider IN (?,?)", id, contract.ProviderAgy, contract.ProviderVibe))
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		serving := row.Serving()
		if _, err := tx.ExecContext(ctx, "DELETE FROM agy_limits WHERE account=? OR (? AND account='main')", id, serving && row.Provider == contract.ProviderAgy); err != nil || !serving {
			return err
		}
		if err := releaseACPRetries(ctx, tx, row.Activation, now); err != nil {
			return err
		}
		return s.wakeWaitingSessions(ctx, tx)
	})
}

// Generations are unique across providers. Older releases parked every
// Antigravity retry at generation zero, before Vibe could report a reset.
func releaseACPRetries(ctx context.Context, tx *sql.Tx, a private.Activation, now time.Time) error {
	if a.Provider == contract.ProviderAgy {
		var legacy int64
		if err := releaseModelRetries(ctx, tx, now, true, &legacy); err != nil {
			return err
		}
	}
	return releaseModelRetries(ctx, tx, now, true, &a.Generation)
}
