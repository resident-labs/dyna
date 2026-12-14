package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// taskAuthority runs in the creation or cancellation write, even when a
// request was already checked by the API. New leads are direct root children.
func taskAuthority(ctx context.Context, q sqlQuery, room contract.RoomID, caller contract.Principal, parent contract.SessionID) error {
	var root contract.SessionID
	if err := q.QueryRowContext(ctx, `SELECT id FROM sessions WHERE room=? AND parent IS NULL AND state='open' AND closed_at IS NULL`, room).Scan(&root); err != nil {
		return err
	}
	if parent != "" && parent != root || caller.Kind != contract.PrincipalOwner && (caller.Kind != contract.PrincipalSession || caller.Session != root) {
		return ErrTreeForbidden
	}
	return nil
}

const taskQuery = `SELECT c.lead,s.name,c.room,c.goal,g.text,g.done_when,c.started_at,c.deadline,c.ended_at,c.state,g.summary
 FROM task_cycles c JOIN sessions s ON s.id=c.lead JOIN goals g ON g.room=c.room AND g.number=c.goal WHERE c.room=?`

func scanTask(row scanner) (contract.Task, error) {
	var t contract.Task
	var goal, start, deadline, end int64
	if err := row.Scan(&t.Lead, &t.Name, &t.Room, &goal, &t.Text, &t.DoneWhen, &start, &deadline, &end, &t.State, &t.Summary); err != nil {
		return t, err
	}
	t.Goal = goalID(goal)
	t.Started = time.UnixMilli(start).UTC()
	t.Deadline = time.UnixMilli(deadline).UTC()
	if end != 0 {
		at := time.UnixMilli(end).UTC()
		t.Ended = &at
	}
	return t, nil
}

// TaskByClientID uses a durable room key, not the expiring session replay
// cache. Even after cancellation, retrying a mandate never renews its clock.
func (s *Store) TaskByClientID(ctx context.Context, room contract.RoomID, id string) (contract.Task, error) {
	return scanTask(s.Read().QueryRowContext(ctx, taskQuery+" AND c.client_id=?", room, id))
}

func (s *Store) ListTasks(ctx context.Context, room contract.RoomID, all bool) ([]contract.Task, error) {
	return queryAll(ctx, s.Read(), scanTask, taskQuery+" AND (? OR c.state='running') ORDER BY c.started_at,c.lead", room, all)
}

func (s *Store) CancelTask(ctx context.Context, room contract.RoomID, caller contract.Principal, lead contract.SessionID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := taskAuthority(ctx, tx, room, caller, ""); err != nil {
			return err
		}
		var state contract.TaskState
		if err := tx.QueryRowContext(ctx, "SELECT state FROM task_cycles WHERE room=? AND lead=?", room, lead).Scan(&state); err != nil {
			return err
		}
		if state != contract.TaskRunning {
			return nil
		}
		return s.finishTask(ctx, tx, lead, contract.TaskCancelled, "Cancelled by "+string(caller.Kind)+".", time.Now())
	})
}

func (s *Store) NextTaskDeadline(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	err := s.Read().QueryRowContext(ctx, "SELECT MIN(deadline) FROM task_cycles WHERE state='running'").Scan(&at)
	if err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

func (s *Store) ExpireTasks(ctx context.Context, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		leads, err := listIDs[contract.SessionID](ctx, tx, "SELECT lead FROM task_cycles WHERE state='running' AND deadline<=? ORDER BY deadline", at.UnixMilli())
		if err != nil {
			return err
		}
		for _, lead := range leads {
			if err := s.finishTask(ctx, tx, lead, contract.TaskExpired, "", at); err != nil {
				return err
			}
		}
		return nil
	})
}

// finishTask closes admission, requests cooperative stops, preserves the
// goal journal and sends one report in the same transaction. It does not
// close sessions, kill processes or depend on a final model call.
func (s *Store) finishTask(ctx context.Context, tx *sql.Tx, lead contract.SessionID, state contract.TaskState, summary string, now time.Time) error {
	var room contract.RoomID
	var root contract.SessionID
	var goal, deadline int64
	var name string
	err := tx.QueryRowContext(ctx, `SELECT c.room,c.goal,c.deadline,s.name,s.parent FROM task_cycles c JOIN sessions s ON s.id=c.lead WHERE c.lead=? AND c.state='running'`, lead).Scan(&room, &goal, &deadline, &name, &root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	at := now.UnixMilli()
	if at >= deadline {
		if state == contract.TaskDone || state == contract.TaskDropped {
			return ErrTaskEnded
		}
		state = contract.TaskExpired
		summary = "Deadline reached."
	}
	if state == contract.TaskDone {
		var busy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_sessions m JOIN sessions c ON c.id=m.session WHERE m.lead=?1 AND c.id!=?1 AND ((`+childAtWork+`) OR EXISTS(SELECT 1 FROM goals g WHERE g.session=c.id AND g.state='active')))`, lead).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return &GoalRefusal{Message: "task children still have work; settle their work before completing the task"}
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE task_cycles SET state=?,ended_at=? WHERE lead=?", state, at, lead); err != nil {
		return err
	}
	if err := s.settleTaskWatches(ctx, tx, lead, root, now); err != nil {
		return err
	}
	if err := s.expireTaskOperations(ctx, tx, lead, now); err != nil {
		return err
	}
	members, err := listIDs[contract.SessionID](ctx, tx, "SELECT session FROM task_sessions WHERE lead=?", lead)
	if err != nil {
		return err
	}
	for _, member := range members {
		var number int64
		err := tx.QueryRowContext(ctx, "UPDATE goals SET state='dropped',summary=?,updated_at=? WHERE session=? AND state='active' RETURNING number", summary, at, member).Scan(&number)
		if err == nil {
			if _, err := s.appendEngineEvent(tx, room, now, contract.GoalEnded{Goal: goalID(number), Session: member, State: contract.GoalDropped, Summary: summary}); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Even goal.done closes admission: the summary is already durable.
		// A denied final model call must not schedule a retry after completion.
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET stop_requested_at=COALESCE(stop_requested_at,?) WHERE session=? AND ended_at IS NULL`, at, member); err != nil {
			return err
		}
		for _, q := range []string{
			"UPDATE sessions SET model_retry_at=-1 WHERE id=? AND model_retry_at>0",
			"DELETE FROM model_retry_inputs WHERE session=?",
			"DELETE FROM replies_owed WHERE session=?",
			"UPDATE deliveries SET wake=0 WHERE to_kind='session' AND to_id=? AND state IN ('pending','taken')",
			"UPDATE boxes SET want='stop',due_at=0 WHERE session=? AND want='run' AND state IN ('pending','creating','starting','stopped')",
		} {
			if _, err := tx.ExecContext(ctx, q, member); err != nil {
				return err
			}
		}
		s.wakePending = append(s.wakePending, member)
	}
	var journal string
	var open, jobs int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT text FROM goal_journal WHERE room=?1 AND goal=?2 ORDER BY number DESC LIMIT 1),''),
 (SELECT COUNT(*) FROM goal_items WHERE room=?1 AND goal=?2 AND state='open'),
 (SELECT SUM(s.shell_jobs) FROM task_sessions m JOIN sessions s ON s.id=m.session WHERE m.lead=?3)`, room, goal, lead).Scan(&journal, &open, &jobs); err != nil {
		return err
	}
	text := fmt.Sprintf("Task %s (%s, %s) %s. %s", name, lead, goalID(goal), state, summary)
	if state != contract.TaskDone {
		text += fmt.Sprintf(" %d open items, %d reported jobs. Already-running processes may continue.", open, jobs)
		if journal != "" {
			text += "\nLast journal entry: " + journal
		}
	}
	body := contract.SessionNotice{Session: root, Text: text}
	seq, err := s.appendEngineEvent(tx, room, now, body)
	if err != nil {
		return err
	}
	return s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: root}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
}

// checkTaskWait runs after turn settlement and the usual job/child checks.
// An unfinished assignment without a real wake gets a single escalation,
// never a model turn whose sole trigger is the previous turn ending.
func (s *Store) checkTaskWait(ctx context.Context, tx *sql.Tx, session contract.SessionID, outcome contract.TurnOutcome) error {
	var idle bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_cycles WHERE lead=?1 AND state='running' AND NOT (
  EXISTS(SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=?1 AND state='pending' AND wake=1)
  OR EXISTS(SELECT 1 FROM questions WHERE session=?1 AND state='pending')
  OR EXISTS(SELECT 1 FROM operations WHERE by_kind='session' AND by_id=?1 AND state IN ('pending','approved','running'))
  OR EXISTS(SELECT 1 FROM pr_owners WHERE session=?1 AND state='open')
  OR EXISTS(SELECT 1 FROM issue_owners WHERE session=?1 AND state='open')
 ))`, session).Scan(&idle); err != nil || !idle {
		return err
	}
	return s.finishTask(ctx, tx, session, contract.TaskBlocked, fmt.Sprintf("Lead turn %s with an unfinished goal and no remaining wake.", outcome), time.Now())
}
