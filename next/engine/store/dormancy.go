package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// quiet is the clock on a session whose list says nothing needs its box: no wake is on its way, and its last turn ended by
// the cutoff.
const quiet = `(EXISTS (SELECT 1 FROM rooms WHERE id=s.room AND paused_at IS NOT NULL) OR NOT EXISTS (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=s.id AND wake=1 AND state='pending' AND state IN ('pending','taken')))
AND EXISTS (SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NOT NULL AND ended_at<=? AND id=(SELECT id FROM turns WHERE session=s.id ORDER BY started_at DESC, rowid DESC LIMIT 1))`

// BoxUpdateNoticeID is the client ID of the notice that a box's update is held up, one per box per update.
func BoxUpdateNoticeID(box contract.BoxID, update string) string {
	return "box-update:" + string(box) + ":" + update
}

// boxUpdateNotice finds that notice among deliveries. It is not work: it holds no close and does not pass to the parent.
const boxUpdateNotice = `EXISTS (SELECT 1 FROM events e WHERE e.seq=d.seq AND e.client_id LIKE 'box-update:%')`

// BoxReadyForDispatch reports whether the box can exchange turn messages. The dispatch write decides whether it can start a new turn.
func (s *Store) BoxReadyForDispatch(ctx context.Context, id contract.SessionID) (bool, error) {
	var ok bool
	err := s.Read().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.id=? AND s.closed_at IS NULL AND s.state='open' AND b.want='run' AND b.state='ready')`, id).Scan(&ok)
	return ok, err
}

// StoppedSessions lists a room's open sessions whose boxes are asleep, stopped and meant to stay so until an input starts them.
func (s *Store) StoppedSessions(ctx context.Context, room contract.RoomID) ([]contract.SessionID, error) {
	return listIDs[contract.SessionID](ctx, s.Read(), `SELECT s.id FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.room=? AND s.closed_at IS NULL AND s.state='open' AND b.want='stop' AND b.state='stopped' ORDER BY s.created_at,s.id`, room)
}

// RunningSessions lists a room's open sessions whose boxes are up and meant to stay up.
func (s *Store) RunningSessions(ctx context.Context, room contract.RoomID) ([]contract.SessionID, error) {
	return listIDs[contract.SessionID](ctx, s.Read(), `SELECT s.id FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.room=? AND s.closed_at IS NULL AND s.state='open' AND b.want='run' AND b.state='ready' ORDER BY s.created_at,s.id`, room)
}

// StopQuiet requests stops for candidates that nothing needs and that have been quiet since the cutoff.
func (s *Store) StopQuiet(ctx context.Context, ids []contract.SessionID, cutoff time.Time) ([]contract.SessionID, error) {
	return s.stopFree(ctx, ids, false, quiet, cutoff.UnixMilli())
}

// StopStartingBox asks for the stop of a box that is still starting, which no turn runs in, and says whether it did.
func (s *Store) StopStartingBox(ctx context.Context, box contract.BoxID) (bool, error) {
	var stopped bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE boxes SET want='stop' WHERE id=? AND want='run' AND state IN ('creating','starting')", box)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		stopped = n > 0
		return err
	})
	return stopped, err
}

// StopStale requests stops for boxes on an old binary, or marked to restart, as soon as nothing runs in them, with no wait.
// Children and host jobs can report to the replacement. WakeStopped starts it again at once. A wake
// on its way does not hold one back: its delivery stays stored, DispatchStale opens no turn on a box nothing needs, and WakeStopped
// starts it again. The stop applies the update, so a notice that it was coming and that no turn read is dropped.
func (s *Store) StopStale(ctx context.Context, ids []contract.SessionID) ([]contract.SessionID, error) {
	// Workflow nodes normally hold their agents. Older boxes can also have
	// a running attempt without a node. Read those sessions once per batch.
	return s.stopFree(ctx, ids, true, `s.id NOT IN (SELECT session FROM agents WHERE state='running')`)
}

// WakeStopped starts a stopped box again for pending input, children and host jobs. A stale stop
// is then a restart, even if the engine itself restarted after the stop.
// A v2 run that holds the box wants it up: a one-shot run, or a persistent run with an item waiting. A paused room waits for its resume.
func (s *Store) WakeStopped(ctx context.Context) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE boxes AS b SET want='run' WHERE want='stop' AND state='stopped' AND EXISTS (SELECT 1 FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.id=b.session AND NOT `+heldAgyBox+` AND s.state='open' AND s.closed_at IS NULL AND r.paused_at IS NULL AND (
			EXISTS (SELECT 1 FROM deliveries d WHERE d.to_kind='session' AND d.to_id=s.id AND d.wake=1 AND d.state='pending' AND d.state IN ('pending','taken'))
			OR EXISTS (SELECT 1 FROM sessions c WHERE c.parent=s.id AND `+childNeedsParent+`)
			OR s.id IN (SELECT o.by_id FROM operations o JOIN hostexec_runs h ON h.op=o.id WHERE `+activeHostJob+`)
			OR EXISTS (SELECT 1 FROM wf_runs wr WHERE wr.session=s.id AND `+workflow2Holds+`)))`)
		return err
	})
}

// stopFree requests stops for the boxes nothing needs, of those that also pass rule. An update stop is a restart, so only
// what runs in a box holds it, and the same write drops their update notices, so no box is seen stopping with one still
// waiting.
func (s *Store) stopFree(ctx context.Context, ids []contract.SessionID, update bool, rule string, args ...any) ([]contract.SessionID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	terminals := s.openTerminals(ids)
	var stopped []contract.SessionID
	err := s.Write(ctx, func(tx *sql.Tx) error {
		held, err := s.responsibilities(ctx, tx, ids, terminals)
		if err != nil {
			return err
		}
		free := make([]contract.SessionID, 0, len(ids))
		for _, id := range ids {
			if !held[id].NeedsBox() || update && !held[id].RunsInBox() {
				free = append(free, id)
			}
		}
		data, err := json.Marshal(free)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `UPDATE boxes SET want='stop' WHERE session IN (SELECT value FROM json_each(?)) AND want='run' AND state='ready' AND EXISTS (SELECT 1 FROM sessions s WHERE s.id=boxes.session AND s.closed_at IS NULL AND s.state!='closing' AND `+rule+`) RETURNING session`, append([]any{string(data)}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id contract.SessionID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			stopped = append(stopped, id)
		}
		if err := rows.Err(); err != nil || !update || len(stopped) == 0 {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		data, err = json.Marshal(stopped)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM deliveries AS d WHERE d.to_kind='session' AND d.to_id IN (SELECT value FROM json_each(?)) AND d.state='pending' AND d.state IN ('pending','taken') AND `+boxUpdateNotice, string(data))
		return err
	})
	return stopped, err
}

// closable holds every rule an idle leaf must pass before the engine closes it unasked, besides its list: its box is down,
// and no input or operation is on its way to it.
const closable = `s.parent IS NOT NULL AND s.closed_at IS NULL AND s.state='open'
AND NOT EXISTS (SELECT 1 FROM standing_tasks WHERE lead=s.id AND state!='cancelled')
AND r.paused_at IS NULL AND (b.state='failed' OR (b.want='stop' AND b.state='stopped'))
AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.to_kind='session' AND d.to_id=s.id AND d.state='pending' AND d.state IN ('pending','taken') AND NOT ` + jobRunningNotice + ` AND NOT ` + boxUpdateNotice + `)
AND NOT EXISTS (SELECT 1 FROM operations o WHERE o.by_kind='session' AND o.by_id=s.id AND o.state IN ('pending','approved','running'))`

// aged is the normal wait. A host at its floor skips it, along with whatever only the 7-day close waits for.
const aged = `b.updated_at<=?`

// atFloor needs a run of samples, so one bad reading closes nothing. Its parameter is the latest time the run may have started.
const atFloor = `h.state='ready' AND h.exec_only=0 AND h.disk_bytes<=h.disk_floor AND h.disk_low_since BETWEEN 1 AND ?`

// closeRoom bounds what eviction may have open on a host. A close that cannot finish stays running and holds its box, so a failure
// common to every box, such as a remote outage, must stop eviction rather than start the rest of the host without admission.
const closeRoom = `(SELECT count(*) FROM boxes c WHERE c.host=b.host AND c.want IN ('close','discard') AND c.state!='deleted' AND c.reason='')<4
AND (SELECT count(*) FROM boxes c WHERE c.host=b.host AND c.want IN ('close','discard') AND c.state!='deleted' AND c.reason!='')<8`

const hostAtFloor = `EXISTS (SELECT 1 FROM hosts h WHERE h.name=b.host AND ` + atFloor + `)`

// dormantClose is the final write check, for both the sweep and disk eviction. Its first parameter says the list allows the 7-day close.
const dormantClose = closable + ` AND ((? AND ` + aged + `) OR ` + hostAtFloor + `)`

func (s *Store) DormantCloseCandidates(ctx context.Context, cutoff time.Time) ([]contract.SessionID, error) {
	return s.closeCandidates(ctx, Held.holdsSevenDay, 200, `SELECT s.id FROM sessions s JOIN rooms r ON r.id=s.room JOIN boxes b ON b.session=s.id WHERE `+closable+` AND `+aged+` ORDER BY b.updated_at,s.id`, cutoff.UnixMilli())
}

// DiskEvictCandidates lists the oldest idle leaves on hosts that have stayed at their floor since lowSince.
// Reading hosts first keeps it cheap when none is low. It takes four at a time, since each close starts its box to archive.
func (s *Store) DiskEvictCandidates(ctx context.Context, lowSince time.Time) ([]contract.SessionID, error) {
	return s.closeCandidates(ctx, Held.holdsEviction, 4, `SELECT s.id FROM hosts h CROSS JOIN boxes b ON b.host=h.name JOIN sessions s ON s.id=b.session JOIN rooms r ON r.id=s.room WHERE `+atFloor+` AND `+closable+` AND `+closeRoom+` ORDER BY b.updated_at,s.id`, lowSince.UnixMilli())
}

// closeCandidates takes the first few the list lets go. It reads them all first, or the sessions held longest would fill the
// limit every time and hide the ones behind them.
func (s *Store) closeCandidates(ctx context.Context, holds func(Held) bool, limit int, query string, args ...any) ([]contract.SessionID, error) {
	ids, err := listIDs[contract.SessionID](ctx, s.Read(), query, args...)
	if err != nil {
		return nil, err
	}
	held, err := s.ResponsibilitiesOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	free := make([]contract.SessionID, 0, min(len(ids), limit))
	for _, id := range ids {
		if !holds(held[id]) && len(free) < limit {
			free = append(free, id)
		}
	}
	return free, nil
}

// MarkDormantClosing rechecks all evidence in the same write as the close intent.
func (s *Store) MarkDormantClosing(ctx context.Context, id contract.SessionID, cutoff, lowSince time.Time) (bool, error) {
	sessions := []contract.SessionID{id}
	terminals := s.openTerminals(sessions)
	var changed bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		list, err := s.responsibilities(ctx, tx, sessions, terminals)
		if err != nil || list[id].holdsEviction() {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE sessions AS s SET state='closing',close_reason=(SELECT CASE WHEN `+hostAtFloor+` THEN 'disk' ELSE 'dormant' END FROM boxes b WHERE b.session=s.id) WHERE s.id=? AND EXISTS (SELECT 1 FROM rooms r JOIN boxes b ON b.session=s.id WHERE r.id=s.room AND `+dormantClose+`)`, lowSince.UnixMilli(), id, !list[id].holdsSevenDay(), cutoff.UnixMilli(), lowSince.UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		if err := s.finishTask(ctx, tx, id, contract.TaskBlocked, "The task lead was evicted.", time.Now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE hostexec_runs SET stopped='closed' WHERE ended_at IS NULL AND grant_id IN (SELECT id FROM grants WHERE to_kind='session' AND to_id=?)`, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE boxes SET want='close',due_at=0 WHERE session=?", id)
		return err
	})
	return changed, err
}

// WakeTerminal reverses a stop when a terminal opens, and tells the box loop, since a stale stop can leave a wake waiting.
func (s *Store) WakeTerminal(ctx context.Context, id contract.BoxID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return ErrRefreshBusy
		}
		var session contract.SessionID
		err := tx.QueryRowContext(ctx, `UPDATE boxes SET want='run' WHERE id=? AND want='stop' RETURNING session`, id).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		s.wakePending = append(s.wakePending, session)
		return nil
	})
}

// CompactionDue says whether a quiet stop should try a compaction first, and for which turn. A quiet period runs from the
// session's last turn, and session.compacted names the turn it tried after, so a failed try is not repeated. A paused room
// spends nothing, so it stops without one. Only local PiG ever asks for one.
func (s *Store) CompactionDue(ctx context.Context, id contract.SessionID) (contract.TurnID, bool, error) {
	var turn sql.NullString
	var due bool
	err := s.Read().QueryRowContext(ctx, `WITH last(id) AS (SELECT id FROM turns WHERE session=?1 ORDER BY started_at DESC, rowid DESC LIMIT 1)
		SELECT (SELECT id FROM last),r.paused_at IS NULL AND (SELECT json_extract(CAST(e.body AS TEXT),'$.turn') FROM events e WHERE e.room=s.room AND e.from_kind='session' AND e.from_id=s.id AND e.type='session.compacted' ORDER BY e.seq DESC LIMIT 1) IS NOT (SELECT id FROM last)
		FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.id=?1`, id).Scan(&turn, &due)
	return contract.TurnID(turn.String), due && turn.Valid, err
}

// NoteBoxHello records what a box said when it started: the handoff generation its container was made for, the harness it was
// told to run, and whether it can hand a conversation over.
func (s *Store) NoteBoxHello(ctx context.Context, box contract.BoxID, req contract.BoxHelloRequest, harness contract.Harness, hostJobs ...contract.BoxHostJob) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		// A new workspace drops every job it cannot restore, including host
		// runs that finished while detached. A retry can lose more host runs
		// since the first hello but must not erase newly launched local jobs.
		var session contract.SessionID
		var retry bool
		if err := tx.QueryRowContext(ctx, `SELECT b.session,?2!='' AND EXISTS
 (SELECT 1 FROM box_workspaces w WHERE w.box=b.id AND w.generation=?2) FROM boxes b WHERE b.id=?1`, box, req.Workspace).Scan(&session, &retry); err != nil {
			return err
		}
		keys := make(map[contract.ShellJobID]string, len(hostJobs))
		for _, job := range hostJobs {
			keys[job.Job] = job.ClientID
		}
		restored := mustJSON(keys)
		var previous sql.NullString
		if retry {
			err := tx.QueryRowContext(ctx, `SELECT ref FROM client_replays WHERE method=? AND caller_kind='session' AND caller_id=? AND client_id=?`, contract.MethodBoxHello, session, req.Workspace).Scan(&previous)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
		} else if err := tx.QueryRowContext(ctx, `SELECT `+lastJobSnapshot+` FROM sessions s WHERE s.id=?`, session).Scan(&previous); err != nil {
			return err
		}
		retired, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO shell_jobs(session,job)
 SELECT ?1,j.value FROM json_each(?2,'$.jobs') j WHERE json_type(?2,'$.jobs')='array'
 AND j.value NOT IN (SELECT key FROM json_each(?3))`, session, previous, restored)
		if err != nil {
			return err
		}
		n, err := retired.RowsAffected()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET shell_jobs=CASE WHEN ? THEN max(0,shell_jobs-?) ELSE ? END WHERE id=?`, retry, n, len(keys), session); err != nil {
			return err
		}
		if !retry && len(keys) > 0 {
			// Remember the offered handles for a lost hello response. A legacy
			// run had no stored handle. Link its replacement to the old name
			// only for an unambiguous pair, never guess between reply targets.
			if _, err := tx.ExecContext(ctx, `WITH old(id) AS (SELECT value FROM json_each(?5,'$.hostJobs')),
 fresh(id,client) AS (SELECT key,value FROM json_each(?4)),
 legacy(id) AS (SELECT f.id FROM fresh f WHERE f.id NOT IN old AND NOT EXISTS (
   SELECT 1 FROM client_replays r JOIN operations o ON o.id=r.ref
   WHERE r.method=?7 AND r.caller_kind='session' AND r.caller_id=?2 AND r.client_id=f.client
   AND json_extract(CAST(o.args AS TEXT),'$.job') IS NOT NULL))
 INSERT OR REPLACE INTO client_replays(method,caller_kind,caller_id,client_id,ref,created_at)
 VALUES(?1,'session',?2,?3,json_object('jobs',(SELECT json_group_array(id) FROM fresh),
 'legacy',(SELECT min(id) FROM (SELECT id FROM old EXCEPT SELECT id FROM fresh) HAVING count(*)=1),
 'replacement',(SELECT min(id) FROM legacy HAVING count(*)=1)),?6)`,
				contract.MethodBoxHello, session, req.Workspace, restored, previous, time.Now().UnixMilli(), contract.MethodOpSubmit); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE boxes SET launch_gen=?,harness=?,can_handoff=?,agy=0 WHERE id=?", req.LaunchGen, harness, req.CanHandoff, box); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO box_workspaces(box,generation,conversations) VALUES(?,?,?)
 ON CONFLICT(box) DO UPDATE SET generation=excluded.generation,conversations=excluded.conversations`, box, req.Workspace, req.Conversations)
		return err
	})
}

// A PiG handoff may wake a retired box only once the old turn settled.
// A stranded local turn requires explicit stop and owner replacement.
const heldAgyBox = `(` + legacyAgyBox + ` AND (s.handoff<=b.launch_gen OR EXISTS (SELECT 1 FROM turns t WHERE t.session=s.id AND t.ended_at IS NULL)))`

// Before hello an empty harness is ambiguous. A compute-only hello records
// both conversation support and the workspace generation, even on older
// engines that left the historical agy placement bit set.
const computeWorkspace = `EXISTS(SELECT 1 FROM box_workspaces w WHERE w.box=b.id AND w.conversations AND w.generation!='')`
const legacyAgyBox = `(b.harness='agy' OR (b.harness='' AND b.agy AND NOT ` + computeWorkspace + `))`

// LegacyAgyLaunch identifies an in-box agy assignment, including boxes
// created for agy before the first hello recorded a harness. A PiG assignment
// can have a historical placement preference; it isn't a live agy binding.
func (s *Store) LegacyAgyLaunch(ctx context.Context, id contract.BoxID) (bool, int64, error) {
	var legacy bool
	var gen int64
	err := s.Read().QueryRowContext(ctx, `SELECT `+legacyAgyBox+`,launch_gen FROM boxes b WHERE id=?`, id).Scan(&legacy, &gen)
	return legacy, gen, err
}

// BoxHarness is the harness assigned at the last hello, empty before hello or for compute only.
func (s *Store) BoxHarness(ctx context.Context, box contract.BoxID) (contract.Harness, error) {
	var harness contract.Harness
	err := s.Read().QueryRowContext(ctx, "SELECT harness FROM boxes WHERE id=?", box).Scan(&harness)
	return harness, err
}

// BoxCanHandoff says the session's box reported at its last hello that it can hand a conversation over.
func (s *Store) BoxCanHandoff(ctx context.Context, box contract.BoxID) (bool, error) {
	var ok bool
	err := s.Read().QueryRowContext(ctx, "SELECT can_handoff FROM boxes WHERE id=?", box).Scan(&ok)
	return ok, err
}

// HandoffFence is the generation of the handoff a session's box was not made for, 0 when there is none: the box that is up was
// launched for the harness the session left, so it takes no new turn and is stale. It is stored, so a restarted engine finds it again.
func (s *Store) HandoffFence(ctx context.Context, session contract.SessionID) (int64, error) {
	var gen int64
	err := s.Read().QueryRowContext(ctx, "SELECT CASE WHEN s.handoff>0 AND b.launch_gen!=s.handoff THEN s.handoff ELSE 0 END FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.id=?", session).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gen, err
}
