package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Settlement has no authority to run another turn. If a stop or result is
// missing after this grace period the root must investigate before retrying.
const settlementLimit = 5 * time.Minute

// A retry of the same cycle must not inherit an earlier attempt's host proof.
type Settlement struct {
	Lead           contract.SessionID
	Cycle, Attempt int64
}

var ErrStandingChanged = errors.New("standing task or settlement changed")

// The scheduler consumes exactly one due marker, including after downtime.
// There is no marker for a busy task and no queue of missed ticks.
func (s *Store) advanceStanding(ctx context.Context, tx *sql.Tx, now time.Time) error {
	at := now.UnixMilli()
	type tick struct {
		Settlement
		state             contract.TaskState
		room              contract.RoomID
		goal, done, brief string
		duration          int64
		safe              bool
	}
	ticks, err := queryAll(ctx, tx, func(row scanner) (v tick, err error) {
		err = row.Scan(&v.Lead, &v.Cycle, &v.Attempt, &v.state, &v.room, &v.goal, &v.done, &v.brief, &v.duration, &v.safe)
		return
	}, `SELECT t.lead,t.cycle,t.settlement,t.state,s.room,t.goal_text,t.done_when,t.brief,t.duration_ms,
  b.state='stopped' AND b.want='stop' AND s.shell_jobs=0 AND c.state!='running'
  AND NOT EXISTS(SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL)
  AND NOT EXISTS(SELECT 1 FROM runtime_workers WHERE session=s.id)
  AND NOT EXISTS(SELECT 1 FROM session_conversations WHERE session=s.id)
  AND NOT EXISTS(SELECT 1 FROM session_handoffs WHERE session=s.id)
  AND (t.cycle=0 OR (b.id=t.proved_box AND b.launch_gen=t.proved_launch AND b.updated_at=t.proved_update
  AND EXISTS(SELECT 1 FROM host_registrations reg JOIN hosts h ON h.name=reg.host AND h.ssh=reg.ssh
    WHERE reg.host=b.host AND reg.id=t.proved_registration AND reg.closed_at=0)))
 FROM standing_tasks t JOIN task_cycles c ON c.lead=t.lead JOIN sessions s ON s.id=t.lead
 JOIN rooms r ON r.id=s.room JOIN boxes b ON b.session=t.lead
 WHERE t.state IN ('waiting','settling') AND t.due_at<=? AND s.state='open' AND r.state='open'
 AND (t.state='settling' OR r.paused_at IS NULL) ORDER BY t.due_at,t.lead`, at)
	if err != nil {
		return err
	}
	for _, v := range ticks {
		if v.state == contract.TaskSettling || !v.safe {
			problem := "The previous stop proof no longer matches the workspace."
			if v.state == contract.TaskSettling {
				problem = "Timed out waiting for the previous turn or its stop to settle."
			}
			if err := s.suspendStanding(ctx, tx, v.Settlement, problem, now); err != nil {
				return err
			}
			continue
		}
		// Late results remain in history. Never deliver them (or an old reply
		// destination, retry or handoff) to the next conversation.
		for _, q := range []string{
			`UPDATE deliveries SET state='read',wake=0 WHERE to_kind='session' AND to_id=? AND state IN ('pending','taken')`,
			`DELETE FROM conversation_receipts WHERE session=?`,
			`DELETE FROM replies_owed WHERE session=?`,
			`DELETE FROM model_retry_inputs WHERE session=?`,
			`DELETE FROM loaded_skills WHERE session=?`,
		} {
			if _, err := tx.ExecContext(ctx, q, v.Lead); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET cleared_at=?,model_retries=0,model_retry_at=0 WHERE id=?`, at, v.Lead); err != nil {
			return err
		}
		var goal int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at)
   SELECT ?1,coalesce(max(number),0)+1,?2,?3,?4,'active',?5,?5 FROM goals WHERE room=?1 RETURNING number`, v.room, v.Lead, v.goal, v.done, at).Scan(&goal); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_cycles SET state='running',goal=?,started_at=?,deadline=?,ended_at=0 WHERE lead=?`, goal, at, at+v.duration, v.Lead); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET cycle=cycle+1,state='running',due_at=0,problem='' WHERE lead=?`, v.Lead); err != nil {
			return err
		}
		if _, err := s.appendEngineEvent(tx, v.room, now, contract.GoalSet{Goal: goalID(goal), Session: v.Lead, Text: v.goal, DoneWhen: v.done}); err != nil {
			return err
		}
		body := contract.SessionNotice{Session: v.Lead, Text: fmt.Sprintf("Standing task cycle %d. Complete only this occurrence with dyna task done. Do not schedule another. No children, host commands, workflows, subscriptions or compose.\nGoal: %s\nDone when: %s\n%s", v.Cycle+1, v.goal, v.done, v.brief)}
		if err := s.taskNotice(ctx, tx, v.room, now, body); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) taskNotice(ctx context.Context, tx *sql.Tx, room contract.RoomID, now time.Time, body contract.SessionNotice) error {
	seq, err := s.appendEngineEvent(tx, room, now, body)
	if err != nil {
		return err
	}
	return s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: body.Session}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
}

func (s *Store) suspendStanding(ctx context.Context, tx *sql.Tx, key Settlement, problem string, now time.Time) error {
	var room contract.RoomID
	var root contract.SessionID
	err := tx.QueryRowContext(ctx, `UPDATE standing_tasks SET state='suspended',problem=?,due_at=0
 WHERE lead=? AND cycle=? AND settlement=? AND state IN ('settling','waiting')
 RETURNING (SELECT room FROM sessions WHERE id=lead),(SELECT parent FROM sessions WHERE id=lead)`, problem, key.Lead, key.Cycle, key.Attempt).Scan(&room, &root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.taskNotice(ctx, tx, room, now, contract.SessionNotice{Session: root, Text: fmt.Sprintf("Standing task %s cycle %d suspended. %s Check settlement before resuming this exact cycle.", key.Lead, key.Cycle, problem)})
}

func (s *Store) SuspendStanding(ctx context.Context, key Settlement, problem string) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return s.suspendStanding(ctx, tx, key, problem, time.Now()) })
}

func (s *Store) ResumeStanding(ctx context.Context, caller contract.Principal, req contract.TaskResumeRequest) (contract.Task, error) {
	var task contract.Task
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := taskAuthority(ctx, tx, req.Room, caller, ""); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET state='settling',settlement=settlement+1,problem='',due_at=?
   WHERE lead=? AND cycle=? AND state='suspended' AND EXISTS(SELECT 1 FROM sessions s JOIN rooms r ON r.id=s.room
    WHERE s.id=lead AND s.room=? AND s.state='open' AND r.state='open' AND r.paused_at IS NULL AND s.shell_jobs=0
    AND NOT EXISTS(SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL))`, time.Now().Add(settlementLimit).UnixMilli(), req.Lead, req.Cycle, req.Room)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrStandingChanged
		}
		task, err = scanTask(tx.QueryRowContext(ctx, taskQuery+" AND c.lead=?", req.Room, req.Lead))
		return err
	})
	return task, err
}

// The live reconciler and TurnEnded both poke this durable queue. A restart
// reacquires every physical proof; an observed BoxStopped is never enough.
func (s *Store) Settlements(ctx context.Context) ([]Settlement, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (k Settlement, err error) { err = row.Scan(&k.Lead, &k.Cycle, &k.Attempt); return }, `SELECT lead,cycle,settlement FROM standing_tasks t WHERE t.state='settling' AND NOT EXISTS(SELECT 1 FROM turns WHERE session=t.lead AND ended_at IS NULL) ORDER BY due_at`)
}

// PrepareSettlement invalidates the conversation before retiring the worker.
// This write does not stop a box with a running turn, job or open terminal.
func (s *Store) PrepareSettlement(ctx context.Context, k Settlement) (bool, error) {
	ids := []contract.SessionID{k.Lead}
	terminals := s.openTerminals(ids)
	var stopped bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var busy bool
		var state contract.BoxState
		err := tx.QueryRowContext(ctx, `SELECT b.state,s.shell_jobs>0
   OR EXISTS(SELECT 1 FROM agents WHERE session=t.lead AND state='running')
   OR EXISTS(SELECT 1 FROM operations WHERE by_kind='session' AND by_id=t.lead AND state IN ('pending','approved','running'))
   FROM standing_tasks t JOIN sessions s ON s.id=t.lead JOIN boxes b ON b.session=s.id
   WHERE t.lead=? AND t.cycle=? AND t.settlement=? AND t.state='settling' AND s.state='open' AND b.want IN ('run','stop')`, k.Lead, k.Cycle, k.Attempt).Scan(&state, &busy)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStandingChanged
		}
		if err != nil {
			return err
		}
		held, err := s.responsibilities(ctx, tx, ids, terminals)
		if err != nil {
			return err
		}
		if busy || held[k.Lead].NeedsBox() {
			return errors.New("work is still running")
		}
		if state != contract.BoxReady && state != contract.BoxStopped {
			return errors.New("workspace stop is uncertain")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_handoffs WHERE session=?`, k.Lead); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_conversations WHERE session=?`, k.Lead); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE boxes SET want='stop',due_at=0 WHERE session=? AND want='run'`, k.Lead); err != nil {
			return err
		}
		stopped = state == contract.BoxStopped
		return nil
	})
	return stopped, err
}

// StandingBox is the exact allocation a retaining stop must cover. A newer
// settlement attempt needs its own evidence, even for the same cycle.
type StandingBox struct {
	key                                Settlement
	ID                                 contract.BoxID
	Room                               contract.RoomID
	Allocation                         RetainedAllocation
	created, updated, launch, creation int64
	image, harness, outcome            string
}

// Read the same proof before host I/O and in the write that advances the cycle.
// A prior failed placement can still hold a runnable box. Never ignore its debt.
func (s *Store) StoppedStandingBox(ctx context.Context, key Settlement) (StandingBox, error) {
	return stoppedStandingBox(ctx, s.Read(), key)
}

func stoppedStandingBox(ctx context.Context, q rowQuerier, key Settlement) (StandingBox, error) {
	p := StandingBox{key: key}
	a := &p.Allocation
	err := q.QueryRowContext(ctx, `SELECT b.id,s.room,b.host,b.slice,reg.id,reg.ssh,b.created_at,b.updated_at,b.launch_gen,b.create_generation,b.image,b.harness,c.state
 FROM standing_tasks t JOIN task_cycles c ON c.lead=t.lead
 JOIN sessions s ON s.id=t.lead AND s.room=c.room JOIN rooms r ON r.id=s.room
 JOIN boxes b ON b.session=s.id JOIN hosts h ON h.name=b.host
 JOIN host_registrations reg ON reg.host=b.host AND reg.ssh=h.ssh AND reg.closed_at=0
 WHERE t.lead=? AND t.cycle=? AND t.settlement=? AND t.state='settling' AND c.state!='running'
 AND s.state='open' AND s.closed_at IS NULL AND r.state='open' AND s.shell_jobs=0
 AND b.state='stopped' AND b.want='stop' AND h.state='ready' AND NOT h.exec_only AND h.ssh!=''
 AND NOT EXISTS(SELECT 1 FROM room_leftovers WHERE box=b.id)
 AND NOT EXISTS(SELECT 1 FROM retained_boxes WHERE box=b.id)
 AND NOT EXISTS(SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM runtime_workers WHERE session=s.id)
 AND NOT EXISTS(SELECT 1 FROM session_conversations WHERE session=s.id)
 AND NOT EXISTS(SELECT 1 FROM session_handoffs WHERE session=s.id)`, key.Lead, key.Cycle, key.Attempt).Scan(
		&p.ID, &p.Room, &a.Host, &a.Slice, &a.Registration, &a.SSH, &p.created, &p.updated, &p.launch, &p.creation, &p.image, &p.harness, &p.outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return p, errors.New("the standing task needs a stopped box on its registered host with no outstanding work or prior allocations")
	}
	return p, err
}

// Commit the host snapshot under the same launch and request fences as the
// physical stop. A future tick checks that no intervening launch replaced it.
func (s *Store) RearmStanding(ctx context.Context, proof StandingBox, current func() bool) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		k := proof.key
		snapshot, err := stoppedStandingBox(ctx, tx, k)
		if err != nil {
			return err
		}
		if snapshot != proof {
			return errors.New("the standing task or its box changed during the stop")
		}
		if !current() {
			return errors.New("the standing task connection changed during the stop")
		}
		now := time.Now().UnixMilli()
		result, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET state='waiting',due_at=?1+every_ms,
   proved_box=?5,proved_registration=?6,proved_launch=?7,proved_update=?8
   WHERE lead=?2 AND cycle=?3 AND settlement=?4 AND state='settling' AND due_at>?1`, now, k.Lead, k.Cycle, k.Attempt, proof.ID, proof.Allocation.Registration, proof.launch, proof.updated)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return ErrStandingChanged
		}
		return err
	})
}
