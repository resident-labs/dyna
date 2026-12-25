package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func taskRequest() contract.TaskStartRequest {
	return contract.TaskStartRequest{ClientID: "port", Name: "port", Profile: "test", Goal: "Port a provider", DoneWhen: "The existing interfaces work", Brief: "Use the native interfaces.", Duration: "30m"}
}

func TestTaskAssignmentSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if st != nil {
			st.Close()
		}
	}()
	s, room, worker, ctx := setupStore(t, st)
	tree, err := st.RoomTree(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	root := contract.Principal{Kind: contract.PrincipalSession, Session: tree.Root()}
	req := taskRequest()
	made, e := s.TaskStart(ctx, root, req)
	if e != nil {
		t.Fatal(e)
	}
	task := made.Task
	if task.Deadline.Sub(task.Started) != 30*time.Minute || task.State != contract.TaskRunning || task.Goal == "" {
		t.Fatalf("task: %+v", task)
	}
	lead := contract.Principal{Kind: contract.PrincipalSession, Session: task.Lead}
	if goals, err := st.ListGoals(ctx, room, contract.GoalListRequest{Session: root.Session}); err != nil || len(goals) != 0 {
		t.Fatalf("root goals: %+v %v", goals, err)
	}
	if _, e := s.GoalItem(ctx, lead, contract.GoalItemRequest{Text: "verify handoff"}); e != nil {
		t.Fatal(e)
	}
	if _, e := s.GoalJournal(ctx, lead, contract.GoalJournalRequest{Text: "adapter ready"}); e != nil {
		t.Fatal(e)
	}
	child, e := s.SessionStart(ctx, lead, contract.SessionStartRequest{Room: room, Name: "helper", Profile: "test", Brief: "Check compatibility.", Goal: "Do the work"})
	if e != nil {
		t.Fatal(e)
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET state='ready' WHERE session IN (?,?)", task.Lead, child.Session)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dispatch := func(id contract.SessionID, turn contract.TurnID, replay bool) store.SessionDispatch {
		t.Helper()
		event, err := s.engineEvent(room, contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		d, err := st.DispatchConversation(ctx, id, turn, event, replay, false, store.ConversationPlan{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := dispatch(task.Lead, "work", false); d.Turn != "work" || len(d.Inputs) != 1 || d.Inputs[0].Reply.Kind != contract.ReplyNone {
		t.Fatalf("initial dispatch: %+v", d)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s = New(st, fakeBoxes{}, fakeProfiles{}, setupNow)
	req.Duration = "24h"
	replay, e := s.TaskStart(ctx, root, req)
	if e != nil || replay.Task != task {
		t.Fatalf("replay changed assignment: %+v %v", replay, e)
	}
	due, err := st.NextTaskDeadline(ctx)
	if err != nil || !due.Equal(task.Deadline) {
		t.Fatalf("restored deadline %v: %v", due, err)
	}
	snapshot, e := s.ContextSnapshot(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: child.Session}, contract.ContextSnapshotRequest{Section: contract.ContextGoal})
	if e != nil || len(snapshot.Sections) != 1 || !strings.Contains(snapshot.Sections[0].Text, task.Deadline.Format(time.RFC3339Nano)) {
		t.Fatalf("descendant context %+v: %v", snapshot, e)
	}
	if err := st.ExpireTasks(ctx, due.Add(-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckTaskAdmission(ctx, child.Session); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.ExpireTasks(ctx, due); err != nil {
			t.Fatal(err)
		}
	}
	if stopped, err := st.StopRequested(ctx, task.Lead); err != nil || stopped != "work" {
		t.Fatalf("stop: %s %v", stopped, err)
	}
	if d := dispatch(task.Lead, "replay", true); d.Turn != "work" || len(d.Inputs) != 0 {
		t.Fatalf("expired prompt replay: %+v", d)
	}
	if d := dispatch(child.Session, "new", false); d.Turn != "" {
		t.Fatalf("expired child started: %+v", d)
	}
	if err := st.CheckTaskAdmission(ctx, child.Session); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("child admission %v", err)
	}
	if err := st.CheckTaskAdmission(ctx, worker); err != nil {
		t.Fatalf("ordinary worker lost authority: %v", err)
	}
	if _, e := s.SessionStart(ctx, lead, contract.SessionStartRequest{Room: room, Name: "late", Profile: "test", Goal: "Do the work"}); e == nil {
		t.Fatal("expired lead created a new child")
	}
	if _, e := s.GoalDone(ctx, lead, contract.GoalDoneRequest{Goal: task.Goal, Summary: "belated success"}); e == nil {
		t.Fatal("late completion")
	}
	if err := st.EndTurn(ctx, task.Lead, contract.TurnOutputRequest{Turn: "work", Outcome: contract.TurnStopped}, contract.Event{ID: "settlement", Time: due, Room: room, From: lead, Body: contract.TurnEnded{Session: task.Lead, Turn: "work", Outcome: contract.TurnStopped}}); err != nil {
		t.Fatal(err)
	}
	var notices int
	var text string
	if err := st.Read().QueryRow(`SELECT count(*),coalesce(max(json_extract(e.body,'$.text')),'') FROM deliveries d JOIN events e ON d.seq=e.seq WHERE d.to_id=? AND e.type='session.notice' AND d.wake=1`, root.Session).Scan(&notices, &text); err != nil || notices != 1 || !strings.Contains(text, "adapter ready") || !strings.Contains(text, "1 open items") {
		t.Fatalf("%d root reports: %q %v", notices, text, err)
	}
	again, e := s.TaskStart(ctx, root, req)
	if e != nil || again.Task.State != contract.TaskExpired || again.Task.Lead != task.Lead || !again.Task.Deadline.Equal(task.Deadline) {
		t.Fatalf("expired replay %+v: %v", again, e)
	}
}

func TestTaskDeadlineAlarmAndAuthority(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	by := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	req := taskRequest()
	for _, bad := range []contract.Duration{"24h1ms", "0s", "2", "-1m", "500us"} {
		req.Duration = bad
		if _, e := s.TaskStart(ctx, by, req); e == nil || e.Code != contract.ErrInvalid {
			t.Fatalf("accepted duration %q: %v", bad, e)
		}
	}
	req.Duration = ""
	made, e := s.TaskStart(ctx, by, req)
	if e != nil || made.Task.Deadline.Sub(made.Task.Started) != 24*time.Hour {
		t.Fatalf("default duration %+v: %v", made, e)
	}
	lead := contract.Principal{Kind: contract.PrincipalSession, Session: made.Task.Lead}
	if _, e := s.TaskStart(ctx, lead, req); e == nil || e.Code != contract.ErrForbidden {
		t.Fatal("participant could authorize a task")
	}
	if _, e := s.TaskCancel(ctx, lead, contract.TaskCancelRequest{Lead: lead.Session}); e == nil || e.Code != contract.ErrForbidden {
		t.Fatal("participant could cancel a task")
	}
	if _, e := s.TaskList(ctx, lead, contract.TaskListRequest{}); e == nil || e.Code != contract.ErrForbidden {
		t.Fatal("participant could list room tasks")
	}
	if _, e := s.GoalSet(ctx, by, contract.GoalSetRequest{Goal: made.Task.Goal, Session: "worker"}); e == nil {
		t.Fatal("task goal escaped")
	}
	if _, e := s.SubscriptionAdd(ctx, lead, contract.SubscriptionAddRequest{Scope: contract.ScopeSession, Session: string(lead.Session), Wake: string(root), Every: "1m"}); e == nil {
		t.Fatal("task subscribed root")
	}
	events, unsubscribe := s.store.Subscribe()
	defer unsubscribe()
	deadlines, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunTaskDeadlines(deadlines) }()
	defer func() { cancel(); <-done }()
	req.Name, req.ClientID, req.Duration = "short", "other", "5ms"
	short, e := s.TaskStart(ctx, by, req)
	if e != nil {
		t.Fatal(e)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			if report, ok := event.Body.(contract.SessionNotice); ok && report.Session == root && strings.Contains(report.Text, string(short.Task.Lead)) {
				goto expired
			}
		case <-timeout:
			t.Fatal("no deadline alarm")
		}
	}
expired:
	active, e := s.TaskList(ctx, by, contract.TaskListRequest{})
	if e != nil || len(active.Tasks) != 1 || active.Tasks[0].Lead != lead.Session {
		t.Fatalf("active tasks: %+v %v", active, e)
	}
	for range 2 {
		if _, e := s.TaskCancel(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.TaskCancelRequest{Room: room, Lead: lead.Session}); e != nil {
			t.Fatal(e)
		}
	}
	if err := s.store.CheckTaskAdmission(ctx, lead.Session); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("cancelled admission %v", err)
	}
}

func TestTaskLeadCompletionAndEscalation(t *testing.T) {
	for _, want := range []contract.TaskState{contract.TaskDone, contract.TaskBlocked, contract.TaskDropped, contract.TaskCancelled} {
		t.Run(string(want), func(t *testing.T) {
			s, room, root, ctx := setupRoot(t)
			by := contract.Principal{Kind: contract.PrincipalSession, Session: root}
			made, e := s.TaskStart(ctx, by, taskRequest())
			if e != nil {
				t.Fatal(e)
			}
			lead := contract.Principal{Kind: contract.PrincipalSession, Session: made.Task.Lead}
			sqlExec(t, s.store, `UPDATE boxes SET state='ready' WHERE session=?`, lead.Session)
			event, err := s.engineEvent(room, contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.store.DispatchConversation(ctx, lead.Session, "lead", event, false, false, store.ConversationPlan{})
			if err != nil || d.Turn != "lead" {
				t.Fatalf("dispatch %+v: %v", d, err)
			}
			outcome := contract.TurnCompleted
			switch want {
			case contract.TaskDone, contract.TaskDropped:
				if got, e := s.GoalDone(ctx, lead, contract.GoalDoneRequest{Summary: "checkpoint", Drop: want == contract.TaskDropped}); e != nil || got.CompletedTurn != d.Turn {
					t.Fatalf("completion: %+v %v", got, e)
				}
			case contract.TaskCancelled:
				if _, e := s.TaskCancel(ctx, by, contract.TaskCancelRequest{Lead: lead.Session}); e != nil {
					t.Fatal(e)
				}
				outcome = contract.TurnStopped
			}
			output := contract.TurnOutputRequest{Turn: d.Turn, Outcome: outcome, Final: "status"}
			// Late failure after goal completion must neither restart the task nor
			// generate a second failure notice about a permanently fenced session.
			if want == contract.TaskDone {
				output.Outcome = contract.TurnFailed
				output.Cause = contract.CauseModelFailed
			}
			if want == contract.TaskBlocked {
				output.Outcome = contract.TurnFailed
				output.Cause = contract.CauseSetupFailed
			}
			ended, err := s.event(room, lead, contract.TurnEnded{Session: lead.Session, Turn: d.Turn, Outcome: output.Outcome, Cause: output.Cause, Final: output.Final})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.store.EndTurn(ctx, lead.Session, output, ended); err != nil {
					t.Fatal(err)
				}
			}
			if rows(t, s.store, "SELECT count(*) FROM turns WHERE id=? AND outcome=?", d.Turn, output.Outcome) != 1 {
				t.Fatalf("lost real outcome %s", output.Outcome)
			}
			if err := s.FailureNotices(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.store.WakeModelRetries(ctx, time.Now().Add(24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if n := rows(t, s.store, "SELECT COUNT(*) FROM model_retry_inputs WHERE session=?", lead.Session); n != 0 {
				t.Fatalf("%d retries", n)
			}
			list, e := s.TaskList(ctx, by, contract.TaskListRequest{All: true})
			if e != nil || len(list.Tasks) != 1 || list.Tasks[0].State != want || list.Tasks[0].Ended == nil {
				t.Fatalf("list %+v %v", list, e)
			}
			if n := rows(t, s.store, "SELECT COUNT(*) FROM deliveries WHERE to_id=? AND wake=1 AND state='pending'", root); n != 1 {
				t.Fatalf("%d root reports", n)
			}
			if n := rows(t, s.store, "SELECT COUNT(*) FROM deliveries WHERE to_id=? AND wake=1 AND state='pending'", lead.Session); n != 0 {
				t.Fatalf("%d self-wakes", n)
			}
		})
	}
}
