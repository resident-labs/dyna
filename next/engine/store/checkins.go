package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// markFailureTold records that a failed turn's own reply already told the parent, unless the parent cannot read it.
func markFailureTold(ctx context.Context, tx *sql.Tx, session contract.SessionID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO checkins(session,failure) SELECT ?1,'turn' WHERE EXISTS (SELECT 1 FROM sessions s JOIN boxes b ON b.session=s.parent WHERE s.id=?1 AND b.state NOT IN ('failed','lost'))
		ON CONFLICT(session) DO UPDATE SET failure='turn' WHERE checkins.failure!='box'`, session)
	return err
}

// modelRetrying includes the due retry waiting for dispatch and the running
// retry. Dispatch clears the deadline, and EndTurn settles the counter/timer.
const modelRetrying = `(s.model_retry_at>0 OR (EXISTS (SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL) AND (s.model_retry_at<0 OR ` + legacyModelRetryPending + `)))`

// A stopped turn neither fails nor recovers. Deferral belongs to the failed
// attempt, never to the session timer, which can now belong to another input.
const failureKey = `CASE WHEN b.state IN ('failed','lost') THEN 'box'
 WHEN EXISTS (SELECT 1 FROM task_sessions m JOIN task_cycles c ON c.lead=m.lead WHERE m.session=s.id AND c.state!='running') THEN ''
 WHEN (SELECT t.outcome='failed' AND NOT EXISTS (SELECT 1 FROM deferred_model_turns WHERE turn=t.id)
 FROM turns t WHERE t.session=s.id AND t.ended_at IS NOT NULL AND t.outcome!='stopped' ORDER BY t.ended_at DESC,t.rowid DESC LIMIT 1) THEN 'turn' ELSE '' END`

// A sleeping root can wake on a report, and explicit host removal also fails dormant boxes.
// Leave in-flight stops and closes alone.
const boxCanReport = `(b.want='run' OR (b.want='stop' AND (b.state='stopped' OR (b.state='failed' AND b.reason='` + HostRemovedReason + `'))))`

// failureRooms lists the rooms with a failure nobody has heard of, or a recovery not yet recorded. A box back from a told
// failure for less than room.FailureSettle has not recovered yet, so it does not bring its room here on every tick.
func failureRooms(ctx context.Context, q sqlQuery, now time.Time) ([]contract.RoomID, error) {
	return listIDs[contract.RoomID](ctx, q, `SELECT DISTINCT s.room FROM sessions s JOIN rooms r ON r.id=s.room JOIN boxes b ON b.session=s.id LEFT JOIN checkins c ON c.session=s.id
		WHERE s.closed_at IS NULL AND s.state='open' AND s.parent IS NOT NULL AND r.paused_at IS NULL AND r.state='open' AND `+failureKey+`!=COALESCE(c.failure,'')
		AND NOT (COALESCE(c.failure,'')='box' AND b.updated_at>?)
		AND (b.state!='lost' OR b.updated_at<=?)
		AND (b.state NOT IN ('failed','lost') OR (`+boxCanReport+` AND EXISTS (
			SELECT 1 FROM sessions root JOIN boxes rb ON rb.session=root.id WHERE root.room=s.room AND root.parent IS NULL
			AND root.closed_at IS NULL AND root.state='open' AND rb.state NOT IN ('failed','lost')
			AND (rb.want='run' OR (rb.want='stop' AND rb.state='stopped')))))
		ORDER BY s.room`, now.Add(-room.FailureSettle).UnixMilli(), now.Add(-room.FailureLostWait).UnixMilli())
}

// todoRooms lists the rooms a pass looks at: open, not paused, with a list that isn't empty or a turn that has gone on for a while.
func todoRooms(ctx context.Context, q sqlQuery, now time.Time) ([]contract.RoomID, error) {
	return listIDs[contract.RoomID](ctx, q, `SELECT id FROM rooms WHERE paused_at IS NULL AND state='open' AND id IN (
		SELECT s.room FROM todos l JOIN sessions s ON s.id=l.session WHERE l.steps!='[]' AND s.closed_at IS NULL
		UNION SELECT s.room FROM turns t JOIN sessions s ON s.id=t.session WHERE t.ended_at IS NULL AND t.started_at<=?) ORDER BY id`, now.Add(-room.TodoAsk).UnixMilli())
}

// wakesQuery finds the sessions of a room that something Dyna sees for itself will wake: a waking input or an operation, a
// timed subscription due within the hour, CI on a PR of theirs (?2 allows for a push that CI has not picked up yet), or a
// message they sent that its reader has not answered. A reader whose box failed, or whose turn has been silent since ?3, counts
// for nothing. What else a session holds is in responsibilityQuery.
var wakesQuery = `WITH ours(id) AS (SELECT id FROM sessions WHERE room=?1 AND closed_at IS NULL)
	SELECT d.to_id FROM deliveries d WHERE d.to_kind='session' AND d.to_id IN ours AND d.wake=1 AND d.state='pending' AND d.state IN ('pending','taken')
	UNION SELECT o.by_id FROM operations o WHERE o.by_kind='session' AND o.by_id IN ours AND o.state IN ('pending','approved','running')
	UNION SELECT wake_id FROM subscriptions WHERE wake_kind='session' AND wake_id IN ours AND enabled=1 AND every_ms>0 AND due_at BETWEEN 1 AND ?4
	UNION SELECT p.session FROM pr_owners p WHERE p.session IN ours AND p.state='open' AND (p.ci='pending' OR p.ci IN ('','none')
		AND EXISTS (SELECT 1 FROM turns t WHERE t.session=p.session AND t.ended_at>?2))
	UNION SELECT e.from_id FROM deliveries d JOIN events e ON e.seq=d.seq JOIN sessions r ON r.id=d.to_id AND r.closed_at IS NULL JOIN boxes b ON b.session=r.id
		WHERE d.to_kind='session' AND d.wake=1 AND d.state IN ('pending','taken') AND e.type='post.created' AND e.from_kind='session' AND e.from_id IN ours
		AND e.from_id!=d.to_id AND b.state NOT IN ('failed','lost')
	UNION SELECT d.reply_target_id FROM turns t JOIN deliveries d ON d.to_kind='session' AND d.to_id=t.session AND d.turn=t.id
		WHERE t.ended_at IS NULL AND MAX(t.started_at,t.active_at)>?3 AND d.reply_kind='final' AND d.reply_target_id IN ours AND d.reply_target_id!=t.session
	UNION SELECT json_extract(r.value,'$.target.session') FROM replies_owed o JOIN sessions c ON c.id=o.session AND c.closed_at IS NULL,json_each(o.replies) r
		WHERE json_extract(r.value,'$.target.session') IN ours AND (c.shell_jobs>0 OR EXISTS (SELECT 1 FROM turns t WHERE t.session=c.id AND t.ended_at IS NULL AND MAX(t.started_at,t.active_at)>?3))`

var checkinFacts = `SELECT s.id,COALESCE(s.parent,''),s.name,s.state='closing',s.created_at,` + modelRetrying + `,b.state,b.updated_at,
	COALESCE(t.id,''),COALESCE(t.started_at,0),MAX(COALESCE(t.started_at,0),COALESCE(t.active_at,0)),COALESCE(t.ended_at,0),COALESCE(t.outcome,''),
	t.id IS NOT NULL AND t.ended_at IS NULL AND EXISTS (SELECT 1 FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind='session' AND d.to_id=s.id AND d.turn=t.id AND e.type='discord.message'),
	COALESCE(l.steps,'[]'),COALESCE(l.nudged,0),COALESCE(l.told,0),COALESCE(l.asked,''),
	CASE WHEN EXISTS (SELECT 1 FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind='session' AND d.to_id=s.id AND d.seq>l.nudge_seq AND e.from_kind!='engine' AND e.from_id!=s.id) THEN 0 ELSE COALESCE(l.nudges,0) END,
	EXISTS (SELECT 1 FROM task_sessions m JOIN task_cycles c ON c.lead=m.lead WHERE m.session=s.id AND c.state!='running'),
	COALESCE(c.reported_at,0),
	EXISTS (SELECT 1 FROM deliveries d WHERE d.to_kind='session' AND d.to_id=s.id AND d.seq=c.report_seq AND d.state IN ('pending','taken')),
	` + failureKey + `,COALESCE(c.failure,''),b.id,COALESCE(b.host,''),NOT ` + boxCanReport + `
	FROM sessions s JOIN boxes b ON b.session=s.id
	LEFT JOIN turns t ON t.id=(SELECT id FROM turns WHERE session=s.id ORDER BY started_at DESC, rowid DESC LIMIT 1)
	LEFT JOIN checkins c ON c.session=s.id LEFT JOIN todos l ON l.session=s.id
	WHERE s.room=? AND s.closed_at IS NULL ORDER BY s.created_at,s.id`

// readCheckinRoom loads what the planners know about one room.
func (s *Store) readCheckinRoom(ctx context.Context, q sqlQuery, id contract.RoomID, now time.Time) ([]room.CheckinSession, error) {
	rows, err := q.QueryContext(ctx, checkinFacts, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	millis := func(value int64) time.Time {
		if value == 0 {
			return time.Time{}
		}
		return time.UnixMilli(value)
	}
	var sessions []room.CheckinSession
	var ids []contract.SessionID
	for rows.Next() {
		var s room.CheckinSession
		var created, boxChanged, started, active, ended, reported int64
		var steps string
		var over bool // its task has ended, so nothing is left to do
		if err := rows.Scan(&s.ID, &s.Parent, &s.Name, &s.Closing, &created, &s.Retrying, &s.Box, &boxChanged,
			&s.Turn, &started, &active, &ended, &s.Outcome, &s.Discord, &steps, &s.Nudged, &s.Told, &s.Asked, &s.Nudges, &over,
			&reported, &s.Unread, &s.Failure, &s.FailureTold, &s.BoxID, &s.Host, &s.BoxQuiet); err != nil {
			return nil, err
		}
		if !over {
			if err := json.Unmarshal([]byte(steps), &s.Steps); err != nil {
				return nil, err
			}
		}
		s.BoxChanged, s.Started, s.Reported = millis(boxChanged), millis(started), millis(reported)
		switch {
		case s.Turn == "":
			s.Last = millis(created)
		case ended == 0:
			s.Last = millis(active)
		default:
			s.Turn, s.Last = "", millis(ended)
		}
		sessions, ids = append(sessions, s), append(ids, s.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	woken, err := listIDs[contract.SessionID](ctx, q, wakesQuery, id, now.Add(-10*time.Minute).UnixMilli(), now.Add(-room.CheckinHung).UnixMilli(), now.Add(time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	held, err := s.responsibilities(ctx, q, ids, nil) // a terminal is the owner's, and wakes nobody
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		s := &sessions[i]
		s.Wakes = s.Box != contract.BoxFailed && s.Box != contract.BoxLost && (slices.Contains(woken, s.ID) || slices.ContainsFunc(held[s.ID], func(item contract.Responsibility) bool {
			switch item.Kind {
			case contract.ResponsibilityShellJob, contract.ResponsibilityHostJob, contract.ResponsibilityWorkflow, contract.ResponsibilityQuestion:
				return true
			}
			return false
		}))
	}
	return sessions, nil
}

// report sends one engine notice and records it against the reader, so a report nobody reads shows.
func (s *Store) report(ctx context.Context, tx *sql.Tx, id contract.RoomID, to contract.SessionID, at time.Time, body contract.EventBody, newEvent func(contract.RoomID, contract.EventBody) (contract.Event, error)) error {
	seq, err := s.wakeNotice(ctx, tx, id, to, body, newEvent)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO checkins(session,reported_at,report_seq) VALUES(?1,?2,?3) ON CONFLICT(session) DO UPDATE SET reported_at=?2,report_seq=?3", to, at.UnixMilli(), seq)
	return err
}

// wakeNotice writes one engine notice and its waking delivery.
func (s *Store) wakeNotice(ctx context.Context, tx *sql.Tx, id contract.RoomID, to contract.SessionID, body contract.EventBody, newEvent func(contract.RoomID, contract.EventBody) (contract.Event, error)) (int64, error) {
	event, err := newEvent(id, body)
	if err != nil {
		return 0, err
	}
	seq, err := s.AppendEvent(tx, event)
	if err != nil {
		return 0, err
	}
	return seq, s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: to}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
}

// turnFailure reads why a session's last turn failed. A model failure keeps its raw error only on turn.ended, so it is not repeated in session.failed.
func turnFailure(ctx context.Context, tx *sql.Tx, id contract.RoomID, session contract.SessionID) (contract.FailureCause, string, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT body FROM events WHERE room=? AND from_kind=? AND from_id=? AND type='turn.ended' ORDER BY seq DESC LIMIT 1", id, contract.PrincipalSession, session).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	var ended contract.TurnEnded
	if err := json.Unmarshal(data, &ended); err != nil {
		return "", "", err
	}
	if ended.Cause == contract.CauseModelFailed {
		return ended.Cause, "", nil
	}
	return ended.Cause, ended.Error, nil
}

// SendFailureNotices tells ancestors of new failures and records recoveries. It writes only when something changed, so
// it can run on every engine tick. Clocks and records live in the store, so a restart repeats nothing and misses nothing.
func (s *Store) SendFailureNotices(ctx context.Context, now time.Time, newEvent func(contract.RoomID, contract.EventBody) (contract.Event, error)) error {
	rooms, err := failureRooms(ctx, s.Read(), now)
	if err != nil || len(rooms) == 0 {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		rooms, err := failureRooms(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, id := range rooms {
			sessions, err := s.readCheckinRoom(ctx, tx, id, now)
			if err != nil {
				return err
			}
			plans, settled := room.PlanFailures(sessions, now)
			for _, plan := range plans {
				for i := range plan.Failures {
					failure := &plan.Failures[i]
					if failure.Box != "" {
						// Host removal unlinks the box before this pass. The transition still names its host.
						if failure.Host == "" {
							err := tx.QueryRowContext(ctx, `SELECT COALESCE(json_extract(body,'$.host'),'') FROM events
								WHERE room=? AND type='box.changed' AND json_extract(body,'$.box')=? AND json_extract(body,'$.to')=?
								ORDER BY seq DESC LIMIT 1`, id, failure.BoxID, failure.Box).Scan(&failure.Host)
							if err != nil && !errors.Is(err, sql.ErrNoRows) {
								return err
							}
						}
						continue
					}
					if failure.Cause, failure.Reason, err = turnFailure(ctx, tx, id, failure.Session); err != nil {
						return err
					}
				}
				if err := s.report(ctx, tx, id, plan.To, now, contract.SessionFailed{To: plan.To, Failures: plan.Failures}, newEvent); err != nil {
					return err
				}
			}
			for session, failure := range settled {
				if _, err := tx.ExecContext(ctx, "INSERT INTO checkins(session,failure) VALUES(?1,?2) ON CONFLICT(session) DO UPDATE SET failure=?2", session, failure); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SendTodoNotices looks at the lists of every room once and sends what room.PlanTodos says. The plan is made again inside the
// write, together with the record of what was sent, so a restart repeats nothing and misses nothing.
func (s *Store) SendTodoNotices(ctx context.Context, now time.Time, newEvent func(contract.RoomID, contract.EventBody) (contract.Event, error)) error {
	rooms, err := todoRooms(ctx, s.Read(), now)
	if err != nil {
		return err
	}
	for _, id := range rooms {
		sessions, err := s.readCheckinRoom(ctx, s.Read(), id, now)
		if err != nil {
			return err
		}
		if plan := room.PlanTodos(sessions, now); len(plan.Ask)+len(plan.Nudge)+len(plan.Reports) == 0 {
			continue
		}
		if err := s.Write(ctx, func(tx *sql.Tx) error { return s.sendTodoNotices(ctx, tx, id, now, newEvent) }); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) sendTodoNotices(ctx context.Context, tx *sql.Tx, id contract.RoomID, now time.Time, newEvent func(contract.RoomID, contract.EventBody) (contract.Event, error)) error {
	sessions, err := s.readCheckinRoom(ctx, tx, id, now)
	if err != nil {
		return err
	}
	byID := make(map[contract.SessionID]room.CheckinSession, len(sessions))
	names := make(map[contract.SessionID]string, len(sessions))
	for _, session := range sessions {
		byID[session.ID], names[session.ID] = session, session.Name
	}
	plan := room.PlanTodos(sessions, now)
	for _, to := range plan.Ask {
		// The turn it is for is running, so the notice needs no wake and never starts another.
		event, err := newEvent(id, contract.SessionNotice{Session: to, Text: room.TodoAskText})
		if err != nil {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		if err := s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: to}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO todos(session,asked) VALUES(?1,?2) ON CONFLICT(session) DO UPDATE SET asked=?2", to, byID[to].Turn); err != nil {
			return err
		}
	}
	for _, to := range plan.Nudge {
		seq, err := s.wakeNotice(ctx, tx, id, to, contract.SessionNotice{Session: to, Text: room.NudgeText(byID[to].Steps)}, newEvent)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE todos SET nudged=1,nudges=?,nudge_seq=? WHERE session=?", byID[to].Nudges+1, seq, to); err != nil {
			return err
		}
	}
	for _, report := range plan.Reports {
		if err := s.report(ctx, tx, id, report.To, now, contract.SessionNotice{Session: report.To, Text: report.ReportText(now, names)}, newEvent); err != nil {
			return err
		}
		for _, stuck := range report.Stuck {
			if _, err := tx.ExecContext(ctx, "UPDATE todos SET told=1 WHERE session=?", stuck.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
