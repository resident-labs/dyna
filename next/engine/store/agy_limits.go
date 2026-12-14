package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// agyKey is the key of the active account's row in agy_limits: its id once an account is active, and "main", the one signed-in account
// from before accounts were added, until then. Importing the signed-in account renames the "main" row to its id, and a switch makes the
// other account's row, if it has one, the one that applies.
const agyKey = `COALESCE(NULLIF((SELECT active FROM agy_account),''),'main')`

// limitAgy records that the account's usage limit resets after seconds, the reset an agy turn's failure stated, and keeps the later of two
// resets. It tells the room once per limit: a limit that was already in force is not told again, whatever the turns still ending on it
// say, since each of them states its own reset a second or two apart. The notice wakes root through the default subscription, so the owner
// hears of it once, whatever the number of sessions the limit holds.
func (s *Store) limitAgy(ctx context.Context, tx *sql.Tx, event contract.Event, seconds int64) (contract.AccountID, error) {
	until := event.Time.Add(time.Duration(seconds) * time.Second)
	ended := event.Body.(contract.TurnEnded)
	// A legacy box has no activation; only then does its signed-in account
	// identify the turn. A switched runtime never inherits the old quota.
	served, err := sessionConversation(ctx, tx, ended.Session)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	var account contract.AccountID
	if served.Turn == ended.Turn && served.Activation.Provider == contract.ProviderAgy {
		account = served.Activation.Account
	} else if err := tx.QueryRowContext(ctx, "SELECT "+agyKey).Scan(&account); err != nil {
		return "", err
	}
	var previous int64
	err = tx.QueryRowContext(ctx, "SELECT until FROM agy_limits WHERE account=?", account).Scan(&previous)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO agy_limits(account,until) VALUES(?,?) ON CONFLICT(account) DO UPDATE SET until=MAX(until,excluded.until)", account, until.UnixMilli()); err != nil {
		return "", err
	}
	if previous > event.Time.UnixMilli() {
		return account, nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return account, err
	}
	format := "15:04"
	if until.UTC().Format("2006-01-02") != event.Time.UTC().Format("2006-01-02") {
		format = "Jan 2, 15:04"
	}
	notice := contract.NoticePosted{Text: fmt.Sprintf("Antigravity quota reached; neon sessions resume at %s UTC", until.UTC().Format(format))}
	_, err = s.AppendEvent(tx, contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(id[:])), Room: event.Room, Time: event.Time, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: notice})
	return account, err
}

// agyLimited says no legacy agy turn or compaction may go out now: the active account's usage limit stands at now (asking Google again
// before the reset only fails again), an account switch is held, whose token swap must not meet a running agy, or the Antigravity
// cutover began, after which no box runs the legacy agy CLI again. It is the one check that decides
// this, for dispatch, the idle compaction and the retry wake alike, and its state is two rows; a limit row at or past its time counts for
// nothing.
func (s *Store) agyLimited(ctx context.Context, q sqlQuery, now time.Time) (bool, error) {
	var held bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_limits WHERE account="+agyKey+" AND until>?) OR COALESCE((SELECT held FROM agy_account),0)=1 OR EXISTS (SELECT 1 FROM agy_cutover)", now.UnixMilli()).Scan(&held)
	return held, err
}

// releaseAgyLimits ends the limits that have reset: it deletes their rows and, in the same transaction, queues a dispatch for every open
// agy session through the path a new input takes, for the streams that are connected; a stopped box is started by WakeStopped, which runs right after this in the same pass and keeps the paused-room rule. A session with a pending waking input starts; the rest stay idle. Nothing else of a
// held session was touched while it was held, so a Stop and an owner's post mean what they always do. A restart keeps the rows, and this
// is what releases them.
func (s *Store) releaseAgyLimits(ctx context.Context, now time.Time) error {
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
		return s.wakeAgySessions(ctx, tx)
	})
}

// AgyLimits returns every Antigravity account whose remembered usage limit has not yet passed.
func (s *Store) AgyLimits(ctx context.Context, now time.Time) (map[contract.AccountID]time.Time, error) {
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

// ClearAgyLimit lifts the remembered usage limit for id and, when id is the active account and no switch is held,
// makes waiting agy retries due now and wakes held agy sessions.
func (s *Store) ClearAgyLimit(ctx context.Context, id contract.AccountID, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var active contract.AccountID
		var held bool
		err := tx.QueryRowContext(ctx, "SELECT active,held FROM agy_account WHERE one=1").Scan(&active, &held)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		isActive := active == id || active == ""
		if isActive {
			if _, err := tx.ExecContext(ctx, "DELETE FROM agy_limits WHERE account=? OR account='main'", id); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, "DELETE FROM agy_limits WHERE account=?", id); err != nil {
				return err
			}
		}
		if !isActive || held {
			return nil
		}
		if err := s.releaseAgyRetries(ctx, tx, now); err != nil {
			return err
		}
		return s.wakeAgySessions(ctx, tx)
	})
}

// A newly published agy account can take pending work immediately unless
// its own quota still holds. A→B→A never erases A's limit.
func (s *Store) releaseAgyRetries(ctx context.Context, tx *sql.Tx, now time.Time) error {
	var limited bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_limits WHERE account="+agyKey+" AND until>?)", now.UnixMilli()).Scan(&limited); err != nil || limited {
		return err
	}
	return releaseModelRetries(ctx, tx, now, true, nil)
}

// wakeAgySessions queues a dispatch for every open agy session, for the streams that are connected, when what held them ends.
func (s *Store) wakeAgySessions(ctx context.Context, tx *sql.Tx) error {
	// A session waiting for its first governed turn has no binding yet;
	// the profile registry, not the compute box, knows its provider.
	var governed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM provider_activations WHERE provider=?)", contract.ProviderAgy).Scan(&governed); err != nil {
		return err
	}
	if governed {
		return s.wakeWaitingSessions(ctx, tx)
	}
	rows, err := tx.QueryContext(ctx, "SELECT s.id FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.state='open' AND s.closed_at IS NULL AND b.harness=?", contract.HarnessAgy)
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
	s.wakePending = append(s.wakePending, ids...)
	return nil
}
