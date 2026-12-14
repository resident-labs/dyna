package approve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type fakeArgs struct {
	contract.OpArgs `json:"-"`
}

func (fakeArgs) OpKind() contract.OpKind { return "test.run" }

type fixture struct {
	s     *Service
	now   time.Time
	class contract.Class
	stale bool
	runs  atomic.Int32
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{now: time.Unix(1000, 0), class: contract.ClassOwner}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.CreateRoom(ctx, "room", "room", f.now); err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		for _, v := range []struct{ id, parent string }{{"root", ""}, {"lead", "root"}, {"worker", "lead"}, {"sibling", "root"}} {
			var parent *string
			if v.parent != "" {
				parent = &v.parent
			}
			if _, err := tx.Exec("INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES(?,?,?,?,?,?,?,?)", v.id, "room", v.id, parent, "test", "pending", "", 1000); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)", "box_"+v.id, v.id, "", "small", "ready", "", "", 1000, 1000); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var ids atomic.Int32
	f.s = New(st, ctx, nil, func() time.Time { return f.now }, 24*time.Hour, func(prefix string) (string, error) { return fmt.Sprintf("%s%d", prefix, ids.Add(1)), nil })
	f.s.Kinds = map[contract.OpKind]Entry{"test.run": {
		Class: func(contract.OpArgs, contract.Principal) contract.Class { return f.class },
		Card: func(context.Context, contract.OpArgs, contract.Principal) contract.Card {
			return contract.Card{Title: "Run"}
		},
		Check: func(context.Context, contract.OpArgs, contract.Principal) error {
			if f.stale {
				return errors.New("changed")
			}
			return nil
		},
		Execute: func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
			f.runs.Add(1)
			return contract.OpResult{}
		},
		Decode: func(json.RawMessage) (contract.OpArgs, error) { return fakeArgs{}, nil },
	}}
	return f
}
func principal(id string) contract.Principal {
	return contract.Principal{Kind: contract.PrincipalSession, Session: contract.SessionID(id)}
}
func (f *fixture) submit(t *testing.T, who contract.Principal) contract.Operation {
	t.Helper()
	op, err := f.s.Submit(context.Background(), who, contract.Operation{Room: "room", Args: fakeArgs{}})
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func TestOwnerRunsEveryClass(t *testing.T) {
	f := setup(t)
	for _, class := range []contract.Class{contract.ClassOwner, contract.ClassAuto} {
		f.class = class
		if op := f.submit(t, contract.Principal{Kind: contract.PrincipalOwner}); op.State != contract.OpDone {
			t.Fatal(op.State)
		}
	}
}
func TestAutoRuns(t *testing.T) {
	f := setup(t)
	f.class = contract.ClassAuto
	if op := f.submit(t, principal("worker")); op.State != contract.OpDone {
		t.Fatal(op.State)
	}
}
func TestOnlyTheOwnerDecidesASessionRequest(t *testing.T) {
	f := setup(t)
	op := f.submit(t, principal("worker"))
	if op.State != contract.OpPending {
		t.Fatal(op.State)
	}
	for _, who := range []string{"root", "lead", "sibling"} {
		if err := f.s.Decide(context.Background(), principal(who), op.ID, contract.OpApproved, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: %v", who, err)
		}
	}
	if err := f.s.Decide(context.Background(), contract.Principal{Kind: contract.PrincipalOwner}, op.ID, contract.OpDenied, "no"); err != nil {
		t.Fatal(err)
	}
}
func TestOwnerClassWaits(t *testing.T) {
	f := setup(t)
	f.class = contract.ClassOwner
	op := f.submit(t, principal("root"))
	if op.State != contract.OpPending {
		t.Fatal(op.State)
	}
	if err := f.s.Decide(context.Background(), principal("root"), op.ID, contract.OpApproved, ""); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}
func TestStaleCheckPreventsExecution(t *testing.T) {
	f := setup(t)
	op := f.submit(t, principal("worker"))
	f.stale = true
	if err := f.s.Decide(context.Background(), contract.Principal{Kind: contract.PrincipalOwner}, op.ID, contract.OpApproved, ""); err != nil {
		t.Fatal(err)
	}
	// A caller waits on the notification, not on a timer or polling.
	sub, cancel := f.s.Store.Subscribe()
	defer cancel()
	for {
		rec, err := f.s.Store.Operation(context.Background(), op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Operation.State == contract.OpFailed {
			if rec.Operation.Result == nil || rec.Operation.Result.Cause != contract.CauseStale {
				t.Fatalf("result %+v", rec.Operation.Result)
			}
			break
		}
		<-sub
	}
	if f.runs.Load() != 0 {
		t.Fatal("executor ran")
	}
}
func TestExpiryAndPendingDedup(t *testing.T) {
	f := setup(t)
	who := principal("worker")
	first := f.submit(t, who)
	if got := f.submit(t, who); got.ID != first.ID {
		t.Fatal("duplicate differs")
	}
	f.now = f.now.Add(25 * time.Hour)
	second := f.submit(t, who)
	if second.ID == first.ID {
		t.Fatal("expired operation reused")
	}
	old, err := f.s.Store.Operation(context.Background(), first.ID)
	if err != nil || old.Operation.State != contract.OpExpired {
		t.Fatalf("old: %+v %v", old, err)
	}
}
func TestOperationEventsAndWakes(t *testing.T) {
	f := setup(t)
	op := f.submit(t, principal("worker"))
	if err := f.s.Decide(context.Background(), contract.Principal{Kind: contract.PrincipalOwner}, op.ID, contract.OpDenied, "declined"); err != nil {
		t.Fatal(err)
	}
	events, err := f.s.Store.Events(context.Background(), "room", 0, 100, nil)
	if err != nil || len(events) != 2 || events[0].Body.EventType() != "op.requested" || events[1].Body.EventType() != "op.decided" {
		t.Fatalf("events %+v, err %v", events, err)
	}
	var worker, others int
	err = f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries WHERE to_id='worker' AND wake=1").Scan(&worker)
	if err != nil {
		t.Fatal(err)
	}
	err = f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries WHERE to_id!='worker'").Scan(&others)
	if err != nil || worker != 1 || others != 0 {
		t.Fatalf("worker %d, others %d, error %v", worker, others, err)
	}
}

func TestWithdrawAuthorization(t *testing.T) {
	f := setup(t)
	op := f.submit(t, principal("worker"))
	if err := f.s.Decide(context.Background(), principal("lead"), op.ID, contract.OpWithdrawn, ""); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if err := f.s.Decide(context.Background(), principal("worker"), op.ID, contract.OpWithdrawn, ""); err != nil {
		t.Fatal(err)
	}
	var count int
	err := f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries WHERE to_id='worker'").Scan(&count)
	if err != nil || count != 0 {
		t.Fatalf("wakes %d, error %v", count, err)
	}
}

func TestImmediateSubmitReturnsResultWithoutWake(t *testing.T) {
	f := setup(t)
	f.class = contract.ClassAuto
	op := f.submit(t, principal("worker"))
	if op.State != contract.OpDone {
		t.Fatal(op.State)
	}
	var count int
	err := f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='op.ran'", "worker").Scan(&count)
	if err != nil || count != 0 {
		t.Fatalf("wakes %d, error %v", count, err)
	}
}

func TestCanceledSubmitWakesWhenExecutionFinishes(t *testing.T) {
	f := setup(t)
	f.class = contract.ClassAuto
	started, release := make(chan struct{}), make(chan struct{})
	entry := f.s.Kinds["test.run"]
	entry.Execute = func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
		close(started)
		<-release
		return contract.OpResult{}
	}
	f.s.Kinds["test.run"] = entry
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan contract.Operation, 1)
	go func() {
		op, _ := f.s.Submit(ctx, principal("worker"), contract.Operation{Room: "room", Args: fakeArgs{}})
		done <- op
	}()
	<-started
	updates, stop := f.s.Store.Subscribe()
	defer stop()
	cancel()
	close(release)
	op := <-done
	for {
		record, err := f.s.Store.Operation(context.Background(), op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Operation.State == contract.OpDone {
			break
		}
		<-updates
	}
	var count int
	err := f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='op.ran' AND d.wake=1", "worker").Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("wakes %d, error %v", count, err)
	}
}

func TestDecideReturnsBeforeExecutorAndWakesSubmitter(t *testing.T) {
	f := setup(t)
	started, release := make(chan struct{}), make(chan struct{})
	entry := f.s.Kinds["test.run"]
	entry.Execute = func(ctx context.Context, _ contract.OpID, _ contract.OpArgs, _ contract.Principal) contract.OpResult {
		close(started)
		<-release
		if ctx.Err() != nil {
			return contract.OpResult{Error: "executor context canceled"}
		}
		return contract.OpResult{}
	}
	f.s.Kinds["test.run"] = entry
	op := f.submit(t, principal("worker"))
	sub, cancel := f.s.Store.Subscribe()
	defer cancel()
	ctx, stop := context.WithCancel(context.Background())
	if err := f.s.Decide(ctx, contract.Principal{Kind: contract.PrincipalOwner}, op.ID, contract.OpApproved, ""); err != nil {
		t.Fatal(err)
	}
	stop()
	<-started
	close(release)
	for {
		record, err := f.s.Store.Operation(context.Background(), op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Operation.State == contract.OpDone {
			break
		}
		<-sub
	}
	var count int
	err := f.s.Store.Read().QueryRow("SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='op.ran' AND d.wake=1", "worker").Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("wakes %d, error %v", count, err)
	}
}

func TestRecoverOperations(t *testing.T) {
	for _, tc := range []struct {
		state, want contract.OpState
		runs        int32
	}{{contract.OpApproved, contract.OpDone, 1}, {contract.OpRunning, contract.OpFailed, 0}, {contract.OpDone, contract.OpDone, 0}} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := setup(t)
			op := f.submit(t, principal("worker"))
			err := f.s.Store.Write(context.Background(), func(tx *sql.Tx) error {
				_, err := f.s.Store.TransitionOperation(tx, op.ID, contract.OpPending, tc.state, nil, nil, contract.Event{}, nil)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			updates, stop := f.s.Store.Subscribe()
			defer stop()
			if err := f.s.Recover(context.Background()); err != nil {
				t.Fatal(err)
			}
			var record store.StoredOperation
			for {
				record, err = f.s.Store.Operation(context.Background(), op.ID)
				if err != nil || record.Operation.State == tc.want {
					break
				}
				<-updates
			}
			if err != nil || record.Operation.State != tc.want || f.runs.Load() != tc.runs {
				t.Fatalf("record %+v, runs %d, error %v", record, f.runs.Load(), err)
			}
			if tc.state == contract.OpRunning && (record.Operation.Result == nil || record.Operation.Result.Cause != contract.CauseInterrupted) {
				t.Fatalf("result %+v", record.Operation.Result)
			}
		})
	}
}

func TestFinishFailureReturnsToSubmit(t *testing.T) {
	f := setup(t)
	f.class = contract.ClassAuto
	entry := f.s.Kinds["test.run"]
	entry.Execute = func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
		f.s.ID = func(string) (string, error) { return "", errors.New("event failure") }
		return contract.OpResult{}
	}
	f.s.Kinds["test.run"] = entry
	op, err := f.s.Submit(context.Background(), principal("worker"), contract.Operation{Room: "room", Args: fakeArgs{}})
	if err == nil {
		t.Fatal("expected finish error")
	}
	record, err := f.s.Store.Operation(context.Background(), op.ID)
	if err != nil || record.Operation.State != contract.OpRunning {
		t.Fatalf("record %+v error %v", record, err)
	}
}

type scopedArgs struct{ fakeArgs }

func (scopedArgs) OperationRoom() contract.RoomID { return "other" }

func TestSubmitRejectsMismatchedArgumentRoom(t *testing.T) {
	f := setup(t)
	_, err := f.s.Submit(context.Background(), principal("worker"), contract.Operation{Room: "room", Args: scopedArgs{}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("mismatched room: %v", err)
	}
}

func TestRecoverDoesNotWaitForExecutor(t *testing.T) {
	f := setup(t)
	op := f.submit(t, principal("worker"))
	if err := f.s.Store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := f.s.Store.TransitionOperation(tx, op.ID, contract.OpPending, contract.OpApproved, nil, nil, contract.Event{}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	entry := f.s.Kinds["test.run"]
	entry.Execute = func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
		close(started)
		<-release
		return contract.OpResult{}
	}
	f.s.Kinds["test.run"] = entry
	updates, stop := f.s.Store.Subscribe()
	defer stop()
	go func() {
		defer close(finished)
		if err := f.s.Recover(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	<-started
	<-finished
	close(release)
	for {
		record, err := f.s.Store.Operation(context.Background(), op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Operation.State == contract.OpDone {
			break
		}
		<-updates
	}
}

func taskFixture(t *testing.T) *fixture {
	t.Helper()
	f := setup(t)
	if err := f.s.Store.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('room',1,'lead','text','done','active',1,1);
INSERT INTO task_cycles(lead,room,goal,client_id,started_at,deadline,state) VALUES('lead','room',1,'key',1,4102444800000,'running');
INSERT INTO task_sessions(session,lead) VALUES('lead','lead'),('worker','lead')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestTaskDeadlineFencesApprovalAndRecoveredQueue(t *testing.T) {
	ctx, f := t.Context(), taskFixture(t)
	pending := f.submit(t, principal("lead"))
	queued := f.submit(t, principal("worker"))
	if err := f.s.Store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE operations SET state='approved' WHERE id=?", queued.ID); err != nil {
			return err
		}
		// Timer hasn't fired; the service clock is still at the original submission time.
		_, err := tx.Exec("UPDATE task_cycles SET deadline=2000000")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Decide(ctx, contract.Principal{Kind: contract.PrincipalOwner}, pending.ID, contract.OpApproved, ""); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.s.Submit(ctx, principal("worker"), contract.Operation{Room: "room", Args: fakeArgs{}}); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("new operation: %v", err)
	}
	entry := f.s.Kinds[queued.Kind]
	entry.Check = func(context.Context, contract.OpArgs, contract.Principal) error {
		t.Error("an expired queued operation reached the executor check")
		return nil
	}
	f.s.Kinds[queued.Kind] = entry
	if err := f.s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.Wait(ctx, queued.ID)
	if err != nil || got.State != contract.OpFailed || got.Result == nil || got.Result.Cause != contract.CauseStale || f.runs.Load() != 0 {
		t.Fatalf("recovered: %+v, runs %d, error %v", got, f.runs.Load(), err)
	}
}

func TestTaskEndDuringOperation(t *testing.T) {
	for _, phase := range []string{"check", "execute"} {
		t.Run(phase, func(t *testing.T) {
			ctx, f := t.Context(), taskFixture(t)
			f.class = contract.ClassAuto
			end := func() error {
				return f.s.Store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.Exec("UPDATE task_cycles SET state='cancelled'")
					return err
				})
			}
			entry := f.s.Kinds["test.run"]
			if phase == "check" {
				checks := 0
				entry.Check = func(context.Context, contract.OpArgs, contract.Principal) error {
					checks++
					if checks == 2 { // after claim, not initial submission
						return end()
					}
					return nil
				}
			} else {
				entry.Execute = func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
					if err := end(); err != nil {
						t.Error(err)
					}
					return contract.OpResult{Output: "actual result"}
				}
			}
			f.s.Kinds["test.run"] = entry
			request := contract.Operation{Room: "room", Kind: "test.run", Args: fakeArgs{}}
			op, err := f.s.SubmitWithClientID(ctx, principal("worker"), request, "key")
			if err != nil {
				t.Fatal(err)
			}
			if phase == "check" {
				if op.State != contract.OpFailed || op.Result == nil || op.Result.Cause != contract.CauseStale || f.runs.Load() != 0 {
					t.Fatalf("expired during check: %+v", op)
				}
			} else if op.State != contract.OpDone || op.Result == nil || op.Result.Output != "actual result" {
				t.Fatalf("running work did not settle: %+v", op)
			}
			if replay, err := f.s.SubmitWithClientID(ctx, principal("worker"), request, "key"); err != nil || replay.ID != op.ID || replay.State != op.State {
				t.Fatalf("replay after task ended: %+v, %v", replay, err)
			}
		})
	}
}
