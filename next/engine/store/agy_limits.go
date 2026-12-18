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
	return a, s.recordACPLimit(ctx, tx, a, event.Room, event.Time, seconds)
}

// Parallel failures extend the hold and fence recovery reads, but never
// restart fast checks or rearm a notice. A late result still gates the old
// account, without asking the room to intervene after a switch.
func (s *Store) recordACPLimit(ctx context.Context, tx *sql.Tx, served private.Activation, room contract.RoomID, now time.Time, seconds int64) error {
	until := now.Add(time.Duration(seconds) * time.Second)
	_, err := tx.ExecContext(ctx, `INSERT INTO agy_limits(account,until,denied_at,last_denial,notice_room)
 VALUES(?1,?2,?3,?3,(SELECT ?4 FROM provider_activations WHERE provider=?5 AND account=?1 AND generation=?6))
 ON CONFLICT(account) DO UPDATE SET until=MAX(until,excluded.until),last_denial=MAX(last_denial,excluded.last_denial),
 denied_at=CASE WHEN until<=?3 THEN ?3 ELSE denied_at END,
 notice_sent=CASE WHEN until<=?3 THEN 0 ELSE notice_sent END,
 notice_room=CASE WHEN until<=?3 THEN excluded.notice_room ELSE notice_room END`, served.Account, until.UnixMilli(), now.UnixMilli(), room, served.Provider, served.Generation)
	return err
}

// NotifyACPLimit wakes the original room once if automatic recovery couldn't
// help. Read the latest reset and consume the notice in the same commit.
func (s *Store) NotifyACPLimit(ctx context.Context, current private.Activation, deniedAt, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var room contract.RoomID
		var reset int64
		err := tx.QueryRowContext(ctx, `SELECT notice_room,until FROM agy_limits WHERE account=?1 AND denied_at=?2 AND until>?3 AND notice_room IS NOT NULL AND NOT notice_sent
 AND EXISTS (SELECT 1 FROM provider_activations WHERE provider=?4 AND generation=?5 AND account=?1 AND state=?6)`, current.Account, millis(deniedAt), now.UnixMilli(), current.Provider, current.Generation, contract.ProviderActive).Scan(&room, &reset)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agy_limits SET notice_sent=1 WHERE account=?", current.Account); err != nil {
			return err
		}
		until := time.UnixMilli(reset)
		format := "15:04"
		if until.UTC().Format("2006-01-02") != now.UTC().Format("2006-01-02") {
			format = "Jan 2, 15:04"
		}
		return s.acpNotice(tx, room, current.Provider, now, fmt.Sprintf("quota reached. This account resets at %s UTC. Dyna is still checking for another eligible account with the same provider. Waiting sessions retry automatically after a switch or reset. Leave their profiles unchanged unless you intend to move them.", until.UTC().Format(format)))
	})
}

// The attempt owns its alert even if the old quota expires during the drain.
// Both failure and restart recovery enter Held once. Never copy runtime errors,
// account names or other private switch details into the room.
func (s *Store) notifyQuotaSwitchHeld(ctx context.Context, tx *sql.Tx, attempt private.Activation, now time.Time) error {
	var room contract.RoomID
	err := tx.QueryRowContext(ctx, `SELECT quota_room FROM provider_activations WHERE provider=? AND attempt=? AND quota_room IS NOT NULL`, attempt.Provider, attempt.Generation).Scan(&room)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return s.acpNotice(tx, room, attempt.Provider, now, "automatic account switch failed after a quota denial. The provider is held and cannot serve work. Ask the owner to check `dyna account list --runtimes`, fix the cause and retry activation with `dyna account activate ACCOUNT --confirm`.")
}

func (s *Store) acpNotice(tx *sql.Tx, room contract.RoomID, provider contract.AccountProvider, now time.Time, text string) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	name := "Antigravity"
	if provider == contract.ProviderVibe {
		name = "Vibe"
	}
	notice := contract.NoticePosted{Text: name + " " + text}
	_, err := s.AppendEvent(tx, contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(id[:])), Room: room, Time: now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: notice})
	return err
}

func acpLimited(ctx context.Context, tx *sql.Tx, a private.Activation, now time.Time) (bool, error) {
	if a.Provider != contract.ProviderAgy && a.Provider != contract.ProviderVibe {
		return false, nil
	}
	var limited bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_limits WHERE account=? AND until>?)", a.Account, now.UnixMilli()).Scan(&limited)
	return limited, err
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

type ACPLimit struct {
	Until, DeniedAt, LastDenial time.Time
	NoticePending               bool
}

// ACPLimits returns every ACP account whose remembered usage limit has not yet passed.
func (s *Store) ACPLimits(ctx context.Context, now time.Time) (map[contract.AccountID]ACPLimit, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT account,until,denied_at,last_denial,notice_room IS NOT NULL AND NOT notice_sent FROM agy_limits WHERE until>?", now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limits := make(map[contract.AccountID]ACPLimit)
	for rows.Next() {
		var account contract.AccountID
		var until, first, last int64
		var pending bool
		if err := rows.Scan(&account, &until, &first, &last, &pending); err != nil {
			return nil, err
		}
		limits[account] = ACPLimit{Until: fromMillis(until), DeniedAt: fromMillis(first), LastDenial: fromMillis(last), NoticePending: pending}
	}
	return limits, rows.Err()
}

// ClearACPLimit releases waiting work only for the currently serving account.
// If a switch is underway its publication will check the new account's quota.
func (s *Store) ClearACPLimit(ctx context.Context, id contract.AccountID, now time.Time) error {
	return s.clearACPLimit(ctx, id, nil, now)
}

// RecoverAgyLimit accepts headroom only for the hold observed before the
// usage read began. Parallel failures can have exactly the same reset.
func (s *Store) RecoverAgyLimit(ctx context.Context, id contract.AccountID, expected ACPLimit, now time.Time) error {
	return s.clearACPLimit(ctx, id, &expected, now)
}

func (s *Store) clearACPLimit(ctx context.Context, id contract.AccountID, expected *ACPLimit, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		row, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE account=? AND provider IN (?,?)", id, contract.ProviderAgy, contract.ProviderVibe))
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		serving := row.Serving()
		if expected != nil {
			result, err := tx.ExecContext(ctx, `DELETE FROM agy_limits WHERE account=? AND until=? AND last_denial=? AND denied_at=?`, id, expected.Until.UnixMilli(), millis(expected.LastDenial), millis(expected.DeniedAt))
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, "DELETE FROM agy_limits WHERE account=? OR (? AND account='main')", id, serving && row.Provider == contract.ProviderAgy); err != nil {
			return err
		}
		if !serving {
			return nil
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
