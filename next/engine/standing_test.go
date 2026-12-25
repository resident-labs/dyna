package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

func standingRequest() contract.TaskStartRequest {
	r := taskRequest()
	r.Ongoing, r.Every = true, "1m"
	return r
}

func TestStandingEnrollmentAndSuspension(t *testing.T) {
	s, room, id, ctx := setupRoot(t)
	root := boxCaller(id)
	req := standingRequest()
	for _, mutate := range []func(*contract.TaskStartRequest){
		func(r *contract.TaskStartRequest) { r.Ongoing = false },
		func(r *contract.TaskStartRequest) { r.Every = "" },
		func(r *contract.TaskStartRequest) { r.Every = "59s" },
		func(r *contract.TaskStartRequest) { r.Compose = "default" },
	} {
		bad := req
		mutate(&bad)
		if _, p := s.TaskStart(ctx, root, bad); p == nil || p.Code != contract.ErrInvalid {
			t.Fatalf("accepted %+v: %v", bad, p)
		}
	}
	out, p := s.TaskStart(ctx, root, req)
	if p != nil {
		t.Fatal(p)
	}
	lead := out.Task.Lead
	st := s.store
	task := func() contract.Task {
		t.Helper()
		v, err := st.TaskByClientID(ctx, room, req.ClientID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	tick := func(at time.Time) {
		t.Helper()
		if err := st.ExpireTasks(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	waiting := task()
	if !waiting.Ongoing || waiting.State != contract.TaskWaiting || waiting.Cycle != 0 || !waiting.Deadline.IsZero() || waiting.Next == nil || waiting.Goal != "" || waiting.Text != req.Goal {
		t.Fatalf("enrollment: %+v", waiting)
	}
	tick(waiting.Next.Add(-time.Millisecond))
	if rows(t, st, `SELECT count(*) FROM boxes WHERE session=? AND state='stopped' AND want='stop'`, lead) != 1 || rows(t, st, `SELECT count(*) FROM deliveries WHERE to_id=?`, lead) != 0 || rows(t, st, `SELECT count(*) FROM goals WHERE session=?`, lead) != 0 {
		t.Fatal("enrollment consumed work")
	}
	if err := st.CheckTaskAdmission(ctx, lead); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("waiting lead admitted: %v", err)
	}
	sqlExec(t, st, "UPDATE rooms SET paused_at=1 WHERE id=?", room)
	tick(*waiting.Next)
	if due, err := st.NextTaskDeadline(ctx); err != nil || !due.IsZero() {
		t.Fatalf("paused timer: %v %v", due, err)
	}
	sqlExec(t, st, "UPDATE rooms SET paused_at=NULL WHERE id=?", room)
	late := waiting.Next.Add(10 * time.Hour)
	tick(late)
	tick(late.Add(time.Minute))
	cycle := task()
	if cycle.Cycle != 1 || cycle.Next != nil || cycle.State != contract.TaskRunning || !cycle.Started.Equal(late) || cycle.Deadline.Sub(late) != 30*time.Minute || rows(t, st, `SELECT count(*) FROM deliveries WHERE to_id=? AND wake`, lead) != 1 {
		t.Fatalf("overlap or catch-up: %+v", cycle)
	}
	if _, p := s.SessionStart(ctx, boxCaller(lead), contract.SessionStartRequest{Room: room, Name: "child", Profile: "test", Goal: "Do the work"}); p == nil {
		t.Fatal("standing lead gained child")
	}
	tick(cycle.Deadline)
	tick(cycle.Deadline.AddDate(0, 1, 0))
	if task().State != contract.TaskSuspended || rows(t, st, `SELECT count(*) FROM standing_history WHERE lead=? AND cycle=1 AND outcome='expired'`, lead) != 1 || rows(t, st, `SELECT count(*) FROM deliveries WHERE to_id=? AND wake`, id) != 1 {
		t.Fatalf("expiry: %+v", task())
	}
	resume := contract.TaskResumeRequest{Lead: lead, Cycle: 1}
	if _, p := s.TaskResume(ctx, boxCaller(lead), resume); p == nil || p.Code != contract.ErrForbidden {
		t.Fatalf("self-resume: %v", p)
	}
	if _, p := s.TaskResume(ctx, root, contract.TaskResumeRequest{Lead: lead, Cycle: 2}); p == nil {
		t.Fatal("wrong cycle resumed")
	}
	if _, p := s.TaskResume(ctx, root, resume); p != nil || task().State != contract.TaskSettling {
		t.Fatalf("resume: %v %+v", p, task())
	}
	pending, err := st.Settlements(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending %+v %v", pending, err)
	}
	if _, p := s.TaskCancel(ctx, root, contract.TaskCancelRequest{Lead: lead}); p != nil {
		t.Fatal(p)
	}
	if err := s.settleStanding(ctx, pending[0]); !errors.Is(err, store.ErrStandingChanged) {
		t.Fatalf("rearm after cancellation: %v", err)
	}
	if _, p := s.TaskResume(ctx, root, resume); p == nil || task().State != contract.TaskCancelled {
		t.Fatalf("cancelled resumed: %v %+v", p, task())
	}
}

func TestStandingRestartAndFreshCycle(t *testing.T) {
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
	s, room, _, ctx := setupStore(t, st)
	tree, err := st.RoomTree(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	req := standingRequest()
	root := boxCaller(tree.Root())
	out, p := s.TaskStart(ctx, root, req)
	if p != nil {
		t.Fatal(p)
	}
	lead := out.Task.Lead
	restart := func() {
		t.Helper()
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		st, err = store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		s = New(st, fakeBoxes{}, fakeProfiles{}, setupNow)
	}
	restart()
	tick := func() contract.Task {
		t.Helper()
		due, err := st.NextTaskDeadline(ctx)
		if err != nil || due.IsZero() {
			t.Fatalf("due: %v %v", due, err)
		}
		if err := st.ExpireTasks(ctx, due); err != nil {
			t.Fatal(err)
		}
		v, err := st.TaskByClientID(ctx, room, req.ClientID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	dispatch := func(turn contract.TurnID) {
		t.Helper()
		sqlExec(t, st, `UPDATE boxes SET state='ready',host='host' WHERE session=?`, lead)
		event, err := s.engineEvent(room, contract.TurnStarted{})
		event.Time = time.Now().Add(time.Minute) // past the preceding turn's input batch window
		if err != nil {
			t.Fatal(err)
		}
		d, err := st.DispatchConversation(ctx, lead, turn, event, false, false, store.ConversationPlan{})
		if err != nil || d.Turn != turn || len(d.Inputs) != 1 || d.Inputs[0].Reply.Kind != contract.ReplyNone {
			t.Fatalf("dispatch: %+v %v", d, err)
		}
		if clear, err := st.TurnCleared(ctx, turn); err != nil || !clear {
			t.Fatalf("not fresh: %t %v", clear, err)
		}
	}
	first := tick()
	dispatch("first")
	if got, p := s.GoalDone(ctx, boxCaller(lead), contract.GoalDoneRequest{Summary: "verified"}); p != nil || got.CompletedTurn != "first" {
		t.Fatalf("completion: %+v %v", got, p)
	}
	if q, err := st.Settlements(ctx); err != nil || len(q) != 0 {
		t.Fatalf("turn was not settled: %+v %v", q, err)
	}
	// The named stop reaches the worker before the MCP acknowledgement.
	// Replaying that output, even after a restart, must agree with the event.
	for range 2 {
		restart()
		if _, p := s.TurnOutput(ctx, boxCaller(lead), contract.TurnOutputRequest{Turn: "first", Outcome: contract.TurnStopped}); p != nil {
			t.Fatal(p)
		}
	}
	if rows(t, st, `SELECT count(*) FROM turns WHERE id='first' AND outcome='completed'`) != 1 ||
		rows(t, st, `SELECT count(*) FROM events WHERE type='turn.ended' AND json_extract(body,'$.turn')='first' AND json_extract(body,'$.outcome')='completed'`) != 1 {
		t.Fatal("task completion stop did not settle successfully")
	}
	q, err := st.Settlements(ctx)
	if err != nil || len(q) != 1 {
		t.Fatalf("settlements: %+v %v", q, err)
	}
	key := q[0]
	if stopped, err := st.PrepareSettlement(ctx, key); err != nil || stopped {
		t.Fatalf("unexpected stop proof %t %v", stopped, err)
	}
	if rows(t, st, `SELECT count(*) FROM deliveries WHERE to_id=? AND wake=1`, root.Session) != 0 {
		t.Fatal("success woke root")
	}
	sqlExec(t, st, `UPDATE boxes SET state='stopped' WHERE session=?`, lead)
	restart()
	// Stopped is not sufficient. A failed proof rolls back the whole transition.
	failed := errors.New("lost acknowledgement")
	runtime := &standingBoxes{err: failed}
	s.boxes = runtime
	resetLifecycle(s)
	sqlExec(t, st, `UPDATE hosts SET ssh='user@host' WHERE name='host'`)
	if err := s.settleStanding(ctx, key); !errors.Is(err, failed) {
		t.Fatalf("failed proof: %v", err)
	}
	if err := st.CheckTaskAdmission(ctx, lead); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("lost proof admission: %v", err)
	}
	// In-flight handlers outlive the worker link. Do not even enter host fencing.
	entered, release := make(chan struct{}), make(chan struct{})
	h := s.standingHandler(lead, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-release }))
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)) }()
	<-entered
	err = s.settleStanding(ctx, key)
	close(release)
	<-done
	if err == nil || err.Error() != "prior provider requests still in flight" {
		t.Fatalf("handler was not a barrier: %v", err)
	}
	runtime.err = nil
	if err := s.settleStanding(ctx, key); err != nil || runtime.stops != 2 || runtime.fenced {
		t.Fatalf("stop proof: %+v %v", runtime, err)
	}
	restart()
	sqlExec(t, st, `INSERT INTO loaded_skills VALUES(?,'previous','prior')`, lead)
	sqlExec(t, st, `UPDATE deliveries SET state='pending' WHERE to_id=?`, lead)
	second := tick()
	if second.State != contract.TaskRunning || second.Cycle != 2 || second.Goal == first.Goal || second.Lead != first.Lead || second.Deadline.Sub(second.Started) != 30*time.Minute {
		t.Fatalf("new cycle: %+v", second)
	}
	if rows(t, st, `SELECT count(*) FROM loaded_skills WHERE session=?`, lead) != 0 {
		t.Fatal("previous cycle skills carried over")
	}
	dispatch("second")
	for turn, want := range map[contract.TurnID]bool{"first": true, "second": false} {
		if got, err := st.CompletedTaskTurn(ctx, room, lead, turn); err != nil || got != want {
			t.Fatalf("completion receipt for %s: %t %v", turn, got, err)
		}
	}
	if rows(t, st, `SELECT count(*) FROM standing_history WHERE lead=? AND cycle=1 AND deadline=? AND outcome='done' AND summary='verified'`, lead, first.Deadline.UnixMilli()) != 1 {
		t.Fatal("history lost")
	}
	if err := st.SuspendStanding(ctx, key, "stale"); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckTaskAdmission(ctx, lead); err != nil {
		t.Fatal(err)
	}
}

func TestStandingSealsRetiredProviderEvenOnResume(t *testing.T) {
	s, c, turn := taskRuntimeTurn(t)
	ctx := t.Context()
	lead := c.Session
	sqlExec(t, s.store, `INSERT INTO standing_tasks(lead,cycle,state,every_ms,duration_ms,due_at,goal_text,done_when,brief) VALUES(?,1,'running',60000,3600000,0,'work','done','')`, lead)
	if _, err := s.store.ClaimWorker(ctx, c, turn); err != nil {
		t.Fatal(err)
	}
	if _, p := s.GoalDone(ctx, boxCaller(lead), contract.GoalDoneRequest{Summary: "verified"}); p != nil {
		t.Fatal(p)
	}
	ended, err := s.event(c.Room, boxCaller(lead), contract.TurnEnded{Session: lead, Turn: turn, Outcome: contract.TurnCompleted})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.EndTurn(ctx, lead, contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnCompleted}, ended); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, s.store, `UPDATE hosts SET ssh='user@host' WHERE name='host'; UPDATE boxes SET state='stopped',want='stop' WHERE session=?1`, lead)
	q, err := s.store.Settlements(ctx)
	if err != nil || len(q) != 1 {
		t.Fatalf("queue: %+v %v", q, err)
	}
	old := q[0]
	host := &retiringHost{result: providerhost.ErrDisconnected}
	s.runtime.host = host
	runtime := &standingBoxes{}
	s.boxes = runtime
	resetLifecycle(s)
	if err := s.settleStanding(ctx, old); !errors.Is(err, providerhost.ErrDisconnected) || runtime.stops != 0 {
		t.Fatalf("unconfirmed provider retirement: %+v %v", runtime, err)
	}
	if err := s.store.SuspendStanding(ctx, old, "unconfirmed"); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, s.store, "SELECT count(*) FROM runtime_workers WHERE session=?", lead); n != 1 {
		t.Fatalf("lost old worker: %d", n)
	}
	resume := contract.TaskResumeRequest{Room: c.Room, Lead: lead, Cycle: 1}
	if _, p := s.TaskResume(ctx, owner, resume); p != nil {
		t.Fatal(p)
	}
	if err := s.settleStanding(ctx, old); !errors.Is(err, store.ErrStandingChanged) {
		t.Fatalf("old settlement after resume: %v", err)
	}
	host.result = nil
	q, err = s.store.Settlements(ctx)
	if err != nil || len(q) != 1 {
		t.Fatalf("queue: %+v %v", q, err)
	}
	if err := s.settleStanding(ctx, q[0]); err != nil || runtime.stops != 1 {
		t.Fatalf("resume: %+v %v", runtime, err)
	}
	next, err := s.store.NextTaskDeadline(ctx)
	if err != nil || !next.After(time.Now()) {
		t.Fatalf("next: %v %v", next, err)
	}
	if err := s.store.ExpireTasks(ctx, next); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, s.store, `UPDATE boxes SET state='ready' WHERE session=?`, lead)
	event, err := s.engineEvent(c.Room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	event.Time = next
	d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), lead, "second", event, false, false, "")
	if err != nil || d.Turn != "second" || d.Conversation.Generation == c.Generation || d.Conversation.Recovery != "" || d.Conversation.Summary != "" {
		t.Fatalf("new authority: %+v %v", d, err)
	}
	if _, err := s.store.ClaimWorker(ctx, c, turn); err == nil {
		t.Fatal("old worker admitted")
	}
	if _, err := s.store.ClaimRuntimeTool(ctx, c, d.Turn, "stale"); err == nil {
		t.Fatal("old callback admitted")
	}
}

func TestStandingAlarmAndUncertainStopSuspendOnce(t *testing.T) {
	s, room, id, ctx := setupRoot(t)
	runtime := &standingBoxes{err: errors.New("stop acknowledgement lost")}
	s.boxes = runtime
	resetLifecycle(s)
	sqlExec(t, s.store, `UPDATE hosts SET ssh='user@host' WHERE name='host'`)
	r := standingRequest()
	out, p := s.TaskStart(ctx, boxCaller(id), r)
	if p != nil {
		t.Fatal(p)
	}
	lead := out.Task.Lead
	sqlExec(t, s.store, `UPDATE standing_tasks SET due_at=? WHERE lead=?`, time.Now().UnixMilli(), lead)
	events, unsubscribe := s.store.Subscribe()
	defer unsubscribe()
	deadlines, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunTaskDeadlines(deadlines) }()
	defer func() { cancel(); <-done }()
	wait := func(match func(contract.EventBody) bool) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case event := <-events:
				if match(event.Body) {
					return
				}
			case <-timeout:
				t.Fatal("no clock or settlement wake")
			}
		}
	}
	wait(func(event contract.EventBody) bool {
		v, ok := event.(contract.SessionNotice)
		return ok && v.Session == lead
	})
	turnctx, stop := context.WithCancel(ctx)
	defer stop()
	ch, p := testChannel(t, s, turnctx, boxCaller(lead))
	if p != nil {
		t.Fatal(p)
	}
	var start contract.TurnStart
	select {
	case msg := <-ch:
		start = msg.Body.(contract.TurnStart)
	case <-time.After(5 * time.Second):
		t.Fatal("no turn")
	}
	if len(start.Inputs) != 1 || !start.Fresh || !strings.Contains(start.Inputs[0].Text, r.Brief) {
		t.Fatalf("fresh work: %+v", start)
	}
	if _, p := s.GoalDone(ctx, boxCaller(lead), contract.GoalDoneRequest{Summary: "done"}); p != nil {
		t.Fatal(p)
	}
	stop()
	for range ch {
	}
	ended, err := s.event(room, boxCaller(lead), contract.TurnEnded{Session: lead, Turn: start.Turn, Outcome: contract.TurnCompleted})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.EndTurn(ctx, lead, contract.TurnOutputRequest{Turn: start.Turn, Outcome: contract.TurnCompleted}, ended); err != nil {
		t.Fatal(err)
	}
	lifecycleDone := make(chan struct{})
	go func() { defer close(lifecycleDone); s.reconciler.Run(deadlines, nil); s.reconciler.Wait() }()
	defer func() { cancel(); <-lifecycleDone }()
	wait(func(event contract.EventBody) bool {
		v, ok := event.(contract.SessionNotice)
		return ok && v.Session == id
	})
	cancel()
	<-done
	if err := s.store.ExpireTasks(ctx, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	tsk, err := s.store.TaskByClientID(ctx, room, r.ClientID)
	if err != nil || tsk.State != contract.TaskSuspended || tsk.Cycle != 1 || runtime.stops != 1 || rows(t, s.store, `SELECT count(*) FROM deliveries WHERE to_id=? AND wake=1`, id) != 1 {
		t.Fatalf("stop did not suspend exactly once: %+v %+v %v", tsk, runtime, err)
	}
}
