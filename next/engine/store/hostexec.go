package store

import (
	"context"
	"database/sql"
	"errors"
	"github.com/resident-labs/dyna/contract"
	"time"
)

var ErrGrantInactive = errors.New("grant no longer active")
var ErrStandingHostexec = errors.New("standing tasks cannot receive host access or run host commands. Use the task's box instead")

// Host grants and jobs can outlive a cycle. Exclude standing leads for their
// whole lifetime, even while waiting between cycles.
func checkHostexecAdmission(ctx context.Context, q rowQuerier, session contract.SessionID) error {
	var standing bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM standing_tasks WHERE lead=?)", session).Scan(&standing); err != nil {
		return err
	}
	if standing {
		return ErrStandingHostexec
	}
	return nil
}

func (s *Store) CheckHostexecAdmission(ctx context.Context, session contract.SessionID) error {
	return checkHostexecAdmission(ctx, s.Read(), session)
}

type HostexecStop string

const (
	HostexecClosed  HostexecStop = "closed"
	HostexecLost    HostexecStop = "lost"
	HostexecTimeout HostexecStop = "timeout"
	HostexecStopped HostexecStop = "stopped" // its session stopped it, as with job stop
)

type HostexecRun struct {
	Op      contract.OpID
	Grant   contract.GrantID
	Host    contract.HostName
	Scope   string
	Timeout contract.DurationMS
	Stopped HostexecStop
	Started time.Time
}

// StartHostexec serializes the last grant check with session close and task end.
func (s *Store) StartHostexec(ctx context.Context, run HostexecRun, who contract.Principal, room contract.RoomID, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkHostexecAdmission(ctx, tx, who.Session); err != nil {
			return err
		}
		if err := checkTaskAdmission(ctx, tx, who.Session); err != nil {
			return err
		}
		r, err := tx.Exec(`INSERT INTO hostexec_runs(op,grant_id,host,scope,started_at,timeout_ms) SELECT ?,id,?,?,?,? FROM grants WHERE id=? AND room=? AND to_kind=? AND to_id=? AND revoked_at IS NULL AND expired_at IS NULL AND EXISTS (SELECT 1 FROM sessions WHERE id=grants.to_id AND state!='closing' AND closed_at IS NULL)`, run.Op, run.Host, run.Scope, now.UnixMilli(), run.Timeout, run.Grant, room, who.Kind, who.Session)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrGrantInactive
		}
		return nil
	})
}

// FinishHostexec records a run's end and returns how it stopped, which a stop during the run decides.
func (s *Store) FinishHostexec(ctx context.Context, id contract.OpID, now time.Time, bytes int, stopped HostexecStop) (HostexecStop, error) {
	var final HostexecStop
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if stopped == HostexecLost {
			_, err := tx.Exec("UPDATE hostexec_runs SET stopped='lost',lost_at=?,output_bytes=? WHERE op=?", now.UnixMilli(), bytes, id)
			final = stopped
			return err
		}
		if _, err := tx.Exec("UPDATE hostexec_runs SET ended_at=?,output_bytes=?,stopped=CASE WHEN stopped IN ('closed','revoked','stopped') THEN stopped ELSE ? END WHERE op=?", now.UnixMilli(), bytes, stopped, id); err != nil {
			return err
		}
		return tx.QueryRow("SELECT stopped FROM hostexec_runs WHERE op=?", id).Scan(&final)
	})
	return final, err
}

// StopHostexecRun marks a running run stopped and returns it. ok is false for a run that has ended or is being stopped
// already, and the returned run is empty for one that has not started.
func (s *Store) StopHostexecRun(ctx context.Context, id contract.OpID) (HostexecRun, bool, error) {
	var run HostexecRun
	var ok bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		run, ok = HostexecRun{}, false
		var ended sql.NullInt64
		err := tx.QueryRow("SELECT op,grant_id,host,scope,timeout_ms,stopped,ended_at FROM hostexec_runs WHERE op=?", id).Scan(&run.Op, &run.Grant, &run.Host, &run.Scope, &run.Timeout, &run.Stopped, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			run = HostexecRun{}
			return nil
		}
		if err != nil || ended.Valid || run.Stopped != "" {
			return err
		}
		if _, err := tx.Exec("UPDATE hostexec_runs SET stopped='stopped' WHERE op=?", id); err != nil {
			return err
		}
		run.Stopped, ok = HostexecStopped, true
		return nil
	})
	return run, ok, err
}

// HostexecStops ends every run whose time is up, as its scope's RuntimeMaxSec has ended it on the host by then, and lists the
// runs still to stop. The time counts from the run's start, or from when it was lost, since a launch in flight then can still
// start its scope up to 30 seconds later. A run with a live runner records its own end before this; one without, such as a run
// a restarted engine found stale or a closed session's run after a restart, would otherwise hold its host and room forever.
func (s *Store) HostexecStops(ctx context.Context, now time.Time) ([]HostexecRun, error) {
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE hostexec_runs SET ended_at=? WHERE ended_at IS NULL AND COALESCE(lost_at,started_at)+30000+timeout_ms+10000<=?", now.UnixMilli(), now.UnixMilli())
		return err
	}); err != nil {
		return nil, err
	}
	return queryAll(ctx, s.read, func(rows scanner) (HostexecRun, error) {
		var r HostexecRun
		if err := rows.Scan(&r.Op, &r.Grant, &r.Host, &r.Scope, &r.Stopped); err != nil {
			return r, err
		}
		return r, nil
	}, "SELECT op,grant_id,host,scope,stopped FROM hostexec_runs WHERE ended_at IS NULL AND stopped!=''")
}

// CompleteHostexecStop waits 30 seconds for a remote launch in flight at a master drop.
// Closed-session runs retain their live runner, which records completion itself.
func (s *Store) CompleteHostexecStop(ctx context.Context, id contract.OpID, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE hostexec_runs SET ended_at=? WHERE op=? AND ended_at IS NULL AND lost_at IS NOT NULL AND lost_at+30000<=?", now.UnixMilli(), id, now.UnixMilli())
		return err
	})
}

// ReadHostexec is the stored run of an operation, which a restarted engine follows on its host.
func (s *Store) ReadHostexec(ctx context.Context, id contract.OpID) (HostexecRun, error) {
	var run HostexecRun
	var started int64
	err := s.read.QueryRowContext(ctx, "SELECT op,grant_id,host,scope,timeout_ms,stopped,started_at FROM hostexec_runs WHERE op=?", id).Scan(&run.Op, &run.Grant, &run.Host, &run.Scope, &run.Timeout, &run.Stopped, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return HostexecRun{}, ErrNotFound
	}
	run.Started = time.UnixMilli(started)
	return run, err
}
