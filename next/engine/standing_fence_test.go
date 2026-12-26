package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type standingBoxes struct {
	fakeBoxes
	fenced, busy, changed bool
	stops                 int
	err                   error
	onStop                func()
}

func (b *standingBoxes) FenceBox(contract.BoxID) (func(bool), bool) {
	if b.busy || b.fenced {
		return nil, false
	}
	b.fenced = true
	return func(retired bool) { b.fenced = retired }, true
}

func (b *standingBoxes) RearmStandingBox(_ context.Context, a store.RetainedAllocation, _ contract.BoxID, _ contract.SessionID, _ contract.RoomID) (func() bool, error) {
	if !b.fenced || a.Registration == 0 || a.SSH == "" {
		return nil, errors.New("unfenced or unregistered stop")
	}
	b.stops++
	if b.onStop != nil {
		b.onStop()
	}
	return func() bool { return !b.changed && b.fenced }, b.err
}

func TestStandingBoxStopProof(t *testing.T) {
	s, _, lead, ctx := setup(t)
	runtime := &standingBoxes{}
	s.boxes = runtime
	resetLifecycle(s)
	sqlExec(t, s.store, `UPDATE hosts SET ssh='user@host' WHERE name='host';
 UPDATE boxes SET state='stopped',want='stop',host='host' WHERE session=?1;
 INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) SELECT room,1,id,'A','B','done',0,0 FROM sessions WHERE id=?1;
 INSERT INTO task_cycles(lead,room,client_id,goal,started_at,deadline,state) SELECT session,room,'client',number,1,2,'done' FROM goals WHERE session=?1;
 INSERT INTO task_sessions(session,lead) VALUES(?1,?1);
 INSERT INTO standing_tasks(lead,cycle,state,every_ms,duration_ms,due_at,goal_text,done_when,brief) VALUES(?1,1,'settling',60000,3600000,9999999999999,'A','B','')`, lead)
	key := store.Settlement{Lead: lead, Cycle: 1}
	refuse := func() {
		t.Helper()
		if err := s.fenceStandingBox(ctx, key); err == nil || runtime.fenced {
			t.Fatalf("accepted unproved stop or leaked fence: %v %+v", err, runtime)
		}
	}
	handle, _ := s.live.CreateSession(lead)
	handle.OpenTerminal()
	refuse()
	handle.CloseTerminal()
	runtime.busy = true
	refuse()
	runtime.busy = false
	sqlExec(t, s.store, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES(?,'a','g','p','c',1)`, lead)
	refuse()
	sqlExec(t, s.store, `DELETE FROM runtime_workers; INSERT INTO room_leftovers(host,room,box,slice) SELECT b.host,s.room,b.id,b.slice FROM boxes b JOIN sessions s ON s.id=b.session WHERE s.id=?`, lead)
	refuse()
	sqlExec(t, s.store, `DELETE FROM room_leftovers`)
	if runtime.stops != 0 {
		t.Fatal("touched the host before joining existing work")
	}
	runtime.err = errors.New("unconfirmed stop")
	refuse()
	runtime.err = nil
	runtime.changed = true
	refuse()
	runtime.changed = false
	runtime.onStop = func() {
		sqlExec(t, s.store, `UPDATE hosts SET ssh='user@other' WHERE name='host'; UPDATE hosts SET ssh='user@host' WHERE name='host'`)
	}
	refuse()
	runtime.onStop = nil
	if err := s.fenceStandingBox(ctx, key); err != nil || runtime.fenced || runtime.stops != 4 {
		t.Fatalf("stop proof: %+v %v", runtime, err)
	}
}
