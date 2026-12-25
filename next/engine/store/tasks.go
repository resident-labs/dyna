package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// CompletedTaskTurn checks the lead's immutable receipt, not the
// current cycle, so a replay after rearming has the same answer.
func (s *Store) CompletedTaskTurn(ctx context.Context, room contract.RoomID, session contract.SessionID, turn contract.TurnID) (bool, error) {
	var completed bool
	err := s.Read().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
 WHERE room=?1 AND from_kind='session' AND from_id=?2 AND type='goal.ended'
 AND seq>(SELECT started_seq FROM turns WHERE id=?3 AND session=?2) AND json_extract(body,'$.completedTurn')=?3)`, room, session, turn).Scan(&completed)
	return completed, err
}

// taskAuthority runs in the creation or cancellation write, even when a
// request was already checked by the API. New leads are direct root children.
func taskAuthority(ctx context.Context, q sqlQuery, room contract.RoomID, caller contract.Principal, parent contract.SessionID) error {
	tree, err := loadTree(ctx, q, room)
	if err != nil {
		return err
	}
	if parent != "" && !tree.IsMember(parent) || caller.Kind != contract.PrincipalOwner && (caller.Kind != contract.PrincipalSession || !tree.IsMember(caller.Session)) {
		return ErrTreeForbidden
	}
	return nil
}

const taskQuery = `SELECT c.lead,s.name,c.room,coalesce(c.goal,0),coalesce(t.goal_text,g.text),coalesce(t.done_when,g.done_when),
 c.started_at,c.deadline,c.ended_at,coalesce(t.state,c.state),coalesce(nullif(t.problem,''),g.summary,''),
 coalesce(t.every_ms,0),coalesce(t.cycle,1),CASE WHEN t.state='waiting' THEN t.due_at ELSE 0 END
 FROM task_cycles c JOIN sessions s ON s.id=c.lead LEFT JOIN standing_tasks t ON t.lead=c.lead
 LEFT JOIN goals g ON g.room=c.room AND g.number=c.goal WHERE c.room=?`

func scanTask(row scanner) (contract.Task, error) {
	var t contract.Task
	var goal, start, deadline, end, every, due int64
	if err := row.Scan(&t.Lead, &t.Name, &t.Room, &goal, &t.Text, &t.DoneWhen, &start, &deadline, &end, &t.State, &t.Summary, &every, &t.Cycle, &due); err != nil {
		return t, err
	}
	if goal != 0 {
		t.Goal = goalID(goal)
		t.Started = time.UnixMilli(start).UTC()
		t.Deadline = time.UnixMilli(deadline).UTC()
	}
	if every > 0 {
		t.Ongoing = true
		t.Every = contract.Duration((time.Duration(every) * time.Millisecond).String())
		if due != 0 {
			at := time.UnixMilli(due).UTC()
			t.Next = &at
		}
	}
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
	return queryAll(ctx, s.Read(), scanTask, taskQuery+" AND (? OR c.state='running' OR t.state!='cancelled') ORDER BY c.started_at,c.lead", room, all)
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
		if state == contract.TaskRunning {
			if err := s.finishTask(ctx, tx, lead, contract.TaskCancelled, "Cancelled by "+string(caller.Kind)+".", time.Now()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET state='cancelled',due_at=0 WHERE lead=?`, lead)
		return err
	})
}

func (s *Store) NextTaskDeadline(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	err := s.Read().QueryRowContext(ctx, `SELECT min(at) FROM (
  SELECT min(deadline) AS at FROM task_cycles WHERE state='running'
  UNION ALL SELECT min(t.due_at) FROM standing_tasks t JOIN sessions s ON s.id=t.lead JOIN rooms r ON r.id=s.room
  WHERE t.state IN ('waiting','settling') AND s.state='open' AND r.state='open' AND (t.state='settling' OR r.paused_at IS NULL))`).Scan(&at)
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
		return s.advanceStanding(ctx, tx, at)
	})
}

// finishTask closes admission, requests cooperative stops, preserves the
// goal journal and sends one report in the same transaction. It does not
// close sessions, kill processes or depend on a final model call.
func (s *Store) finishTask(ctx context.Context, tx *sql.Tx, lead contract.SessionID, state contract.TaskState, summary string, now time.Time) error {
	var id contract.RoomID
	var root contract.SessionID
	var goal, deadline int64
	var name string
	err := tx.QueryRowContext(ctx, `SELECT c.room,c.goal,c.deadline,s.name,s.parent FROM task_cycles c JOIN sessions s ON s.id=c.lead WHERE c.lead=? AND c.state='running'`, lead).Scan(&id, &goal, &deadline, &name, &root)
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
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_sessions m JOIN sessions c ON c.id=m.session WHERE m.lead=?1 AND c.id!=?1 AND (`+childAtWork+`))`, lead).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return &TaskRefusal{Message: "task children still have work; settle their work before completing the task"}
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
			if _, err := s.appendEngineEvent(tx, id, now, contract.GoalEnded{Goal: goalID(number), Session: member, State: contract.GoalDropped, Summary: summary}); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Even task.done closes admission: the summary is already durable.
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
	var cycle int64
	err = tx.QueryRowContext(ctx, `SELECT cycle FROM standing_tasks WHERE lead=?`, lead).Scan(&cycle)
	if err == nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO standing_history(lead,cycle,goal,started_at,deadline,ended_at,outcome,summary)
    SELECT lead,?,goal,started_at,deadline,ended_at,state,? FROM task_cycles WHERE lead=?`, cycle, summary, lead); err != nil {
			return err
		}
		next := contract.TaskSuspended
		var due int64
		switch state {
		case contract.TaskDone:
			next, due = contract.TaskSettling, now.Add(settlementLimit).UnixMilli()
		case contract.TaskCancelled:
			next = contract.TaskCancelled
		}
		_, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET state=?,due_at=?,settlement=settlement+1 WHERE lead=?`, next, due, lead)
		if err != nil || state == contract.TaskDone {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	steps, err := readTodo(ctx, tx, lead)
	if err != nil {
		return err
	}
	var jobs int
	if err := tx.QueryRowContext(ctx, `SELECT SUM(s.shell_jobs) FROM task_sessions m JOIN sessions s ON s.id=m.session WHERE m.lead=?`, lead).Scan(&jobs); err != nil {
		return err
	}
	text := fmt.Sprintf("Task %s (%s) %s. %s", name, lead, state, summary)
	if cycle > 0 && state != contract.TaskCancelled {
		text += fmt.Sprintf(" Cycle %d suspended; resume this exact cycle only after checking the result.", cycle)
	}
	if state != contract.TaskDone {
		text += fmt.Sprintf(" %d reported jobs. Already-running processes may continue.", jobs)
		if left := room.Unfinished(steps); len(left) > 0 {
			text += " Its list still has " + room.StepList(left) + "."
		}
	}
	return s.taskNotice(ctx, tx, id, now, contract.SessionNotice{Session: root, Text: text})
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
	return s.finishTask(ctx, tx, session, contract.TaskBlocked, fmt.Sprintf("Lead turn %s with an unfinished task and no remaining wake.", outcome), time.Now())
}

// TaskRefusal is a task that can't end yet, with what to do first.
type TaskRefusal struct{ Message string }

func (e *TaskRefusal) Error() string { return e.Message }

func goalID(number int64) contract.GoalID { return contract.GoalID(fmt.Sprintf("g%d", number)) }

// EndTask ends the caller's own running task as done. The response names the turn it was called in, which finishTask stops.
func (s *Store) EndTask(ctx context.Context, summary string, event contract.Event) (contract.TaskDoneResponse, error) {
	var response contract.TaskDoneResponse
	lead := event.From.Session
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkTaskAdmission(ctx, tx, lead); err != nil {
			return err
		}
		var goal int64
		err := tx.QueryRowContext(ctx, `UPDATE goals SET state='done',summary=?1,updated_at=?2 WHERE (room,number)=(SELECT room,goal FROM task_cycles WHERE lead=?3 AND state='running') RETURNING number`,
			summary, event.Time.UnixMilli(), lead).Scan(&goal)
		if errors.Is(err, sql.ErrNoRows) {
			return &TaskRefusal{Message: "you lead no running task, so there is nothing to end"}
		}
		if err != nil {
			return err
		}
		// Read the turn before finishTask asks it to stop. A refusal, such as a deadline reached meanwhile, undoes all of this.
		err = tx.QueryRowContext(ctx, "SELECT id FROM turns WHERE session=? AND ended_at IS NULL AND stop_requested_at IS NULL", lead).Scan(&response.CompletedTurn)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		event.Body = contract.GoalEnded{Goal: goalID(goal), Session: lead, State: contract.GoalDone, Summary: summary, CompletedTurn: response.CompletedTurn}
		if _, err := s.AppendEvent(tx, event); err != nil {
			return err
		}
		return s.finishTask(ctx, tx, lead, contract.TaskDone, summary, time.Now())
	})
	if err != nil {
		return contract.TaskDoneResponse{}, err
	}
	return response, nil
}
