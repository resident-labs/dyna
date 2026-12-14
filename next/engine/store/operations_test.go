package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestOperationAtomicDedupAndTransition(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	record := StoredOperation{Operation: contract.Operation{ID: "op", Kind: "test.run", Room: "room", By: contract.Principal{Kind: contract.PrincipalOwner}, Class: contract.ClassOwner, State: contract.OpPending, Created: now, Expires: now.Add(time.Hour), Card: contract.Card{Title: "Run"}}, Args: json.RawMessage(`{"x":1}`)}
	event := contract.Event{ID: "event", Time: now, Room: "room", From: record.Operation.By, Body: contract.PostCreated{Text: "requested"}}
	err = s.Write(ctx, func(tx *sql.Tx) error { return s.InsertOperation(tx, record, event, nil) })
	if err != nil {
		t.Fatal(err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		found, err := s.PendingOperation(tx, "room", record.Operation.By, record.Operation.Kind, record.Args)
		if err != nil || found.Operation.ID != "op" {
			t.Fatalf("pending: %+v %v", found, err)
		}
		other := record
		other.Operation.ID = "other"
		return s.InsertOperation(tx, other, contract.Event{}, nil)
	})
	if err == nil {
		t.Fatal("duplicate pending operation accepted")
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		ok, err := s.TransitionOperation(tx, "op", contract.OpApproved, contract.OpDone, nil, nil, event, nil)
		if err != nil || ok {
			t.Fatalf("incorrect transition: %v %v", ok, err)
		}
		ok, err = s.TransitionOperation(tx, "op", contract.OpPending, contract.OpExpired, nil, nil, event, nil)
		if err == nil || ok {
			t.Fatal("duplicate event must roll back")
		}
		return err
	})
	if err == nil {
		t.Fatal("expected event failure")
	}
	got, err := s.Operation(ctx, "op")
	if err != nil || got.Operation.State != contract.OpPending || string(got.Args) != string(record.Args) {
		t.Fatalf("operation: %+v %v", got, err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		ok, err := s.TransitionOperation(tx, "op", contract.OpPending, contract.OpExpired, nil, nil, contract.Event{}, nil)
		if !ok || err != nil {
			return errors.New("transition failed")
		}
		record.Operation.ID = "replacement"
		return s.InsertOperation(tx, record, contract.Event{}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
}

const addOperationTask = addGoal + ";" + addChild + `;
INSERT INTO task_cycles(lead,room,goal,client_id,started_at,deadline,state) VALUES('s','r',1,'key',1,4102444800000,'running');
INSERT INTO task_sessions(session,lead) VALUES('s','s'),('c','s')`

func TestTaskEndExpiresOnlyItsPendingOperations(t *testing.T) {
	ctx, s, now := t.Context(), responsibilityStore(t), time.Now()
	if _, err := s.writer.Exec(addOperationTask); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		for _, tc := range []struct {
			id    contract.OpID
			by    contract.SessionID
			state contract.OpState
		}{{"lead", "s", contract.OpPending}, {"child", "c", contract.OpPending}, {"other", "other", contract.OpPending}, {"approved", "s", contract.OpApproved}, {"running", "c", contract.OpRunning}} {
			op := contract.Operation{ID: tc.id, By: contract.Principal{Kind: contract.PrincipalSession, Session: tc.by}, Room: "r", Kind: "test.run", State: tc.state, Created: now}
			if err := s.InsertOperation(tx, StoredOperation{Operation: op, Args: json.RawMessage(`{}`)}, contract.Event{}, nil); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE task_cycles SET state='cancelled'"); err != nil {
			return err
		}
		return s.expireTaskOperations(ctx, tx, "s", now)
	}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[contract.OpID]contract.OpState{"lead": contract.OpExpired, "child": contract.OpExpired, "other": contract.OpPending, "approved": contract.OpApproved, "running": contract.OpRunning} {
		got, err := s.Operation(ctx, id)
		if err != nil || got.Operation.State != want {
			t.Fatalf("%s: %+v, %v", id, got, err)
		}
	}
	if events, err := s.Events(ctx, "r", 0, 10, nil); err != nil || len(events) != 2 {
		t.Fatalf("expected two decisions: %+v, %v", events, err)
	}
	// Even an operation that was already claimed cannot register a new host run.
	who := contract.Principal{Kind: contract.PrincipalSession, Session: "c"}
	if err := s.StartHostexec(ctx, HostexecRun{Op: "running"}, who, "r", now); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("start host run: %v", err)
	}
}
