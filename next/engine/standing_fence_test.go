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
	return func() bool { return !b.changed && b.fenced }, b.err
}

func TestStandingBoxStopProof(t *testing.T) {
	s, _, lead, ctx := setup(t)
	runtime := &standingBoxes{}
	s.boxes = runtime
	resetLifecycle(s)
	sqlExec(t, s.store, `UPDATE hosts SET ssh='user@host' WHERE name='host';
 UPDATE boxes SET state='stopped',want='stop',host='host' WHERE session=?1;
 UPDATE goals SET state='done' WHERE session=?1;
 INSERT INTO task_cycles(lead,room,client_id,goal,started_at,deadline,state) SELECT session,room,'client',number,1,2,'done' FROM goals WHERE session=?1;
 INSERT INTO task_sessions(session,lead) VALUES(?1,?1);
 INSERT INTO standing_tasks(lead,cycle,state,every_ms,duration_ms,due_at,goal_text,done_when,brief) VALUES(?1,1,'settling',60000,3600000,9999999999999,'A','B','')`, lead)
	refuse := func() {
		t.Helper()
		if release, _, err := s.fenceStandingBox(ctx, lead, 1); err == nil || release != nil || runtime.fenced {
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
	release, recheck, err := s.fenceStandingBox(ctx, lead, 1)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.stops != 2 || !runtime.fenced {
		t.Fatalf("stop or fence missing: %+v", runtime)
	}
	if err := s.store.Write(ctx, recheck); err != nil {
		t.Fatal(err)
	}
	runtime.changed = true
	if err := s.store.Write(ctx, recheck); err == nil {
		t.Fatal("lost listener proof accepted")
	}
	runtime.changed = false
	sqlExec(t, s.store, `UPDATE hosts SET ssh='user@other' WHERE name='host'; UPDATE hosts SET ssh='user@host' WHERE name='host'`)
	if err := s.store.Write(ctx, recheck); err == nil {
		t.Fatal("same address with a different host registration accepted")
	}
	release()
	if runtime.fenced {
		t.Fatal("release permanently retired the reusable ID")
	}
}
