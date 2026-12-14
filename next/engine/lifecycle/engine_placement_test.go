package lifecycle

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestEnginePlacementOneObservationForRootAndWaitingBoxes(t *testing.T) {
	rig := newHostRig(t)
	r := rig.r
	observer := storetest.EngineObserver(t, rig.st, "h")
	r.SetHostHealth(func(contract.HostName) contract.HostHealth { return contract.HostDegraded })
	r.hosts["h"] = 4 // Observe reservations before any host steps can launch.
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE boxes SET state='stopped',want='stop',slice='old';
 INSERT INTO sessions(id,room,parent,name,profile,state,goal,created_at) VALUES('child','r','s','child','p','open','',2);
 INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at,want) VALUES('fresh','child',NULL,'','agent','pending','','',2,2,'run')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// An open child wakes its parent even without a new delivery. A degraded
	// host normally allows existing images; proof is a separate requirement.
	if b := rig.pass(); b.State != contract.BoxStopped || b.Host != "h" || b.Slice != "old" {
		t.Fatalf("unproven wake: %+v", b)
	}
	r.SetPlacementObserver(observer)
	current := false
	observer.Current = func() bool { return current }
	observer.During = func() {
		if !r.pass.TryLock() {
			t.Fatal("observation under scheduler lock")
		}
		r.pass.Unlock()
		rig.st.LockAdmission()()
		if p := r.ObservePlacement(rig.ctx, sessionPlacement, func(context.Context, box.Host) bool { return true }); p != nil {
			t.Fatal("nested placement observation")
		}
	}
	for range 5 {
		if b := rig.pass(); b.State != contract.BoxStopped {
			t.Fatalf("unproven wake: %+v", b)
		}
	}
	if observer.Calls != 1 {
		t.Fatalf("kick storm: %d observations", observer.Calls)
	}
	current = true
	rig.now = rig.now.Add(10 * time.Second)
	if b := rig.pass(); b.State != contract.BoxStarting || b.Session != "s" || b.Host != "h" || b.Slice != "old" || b.Image != "image" {
		t.Fatalf("root wake: %+v", b)
	}
	fresh, err := rig.st.Box(rig.ctx, "fresh")
	if err != nil || fresh.State != contract.BoxCreating || fresh.Host != "h" || observer.Calls != 2 {
		t.Fatalf("child %+v, observations %d: %v", fresh, observer.Calls, err)
	}
	rig.now = rig.now.Add(10 * time.Second)
	rig.pass()
	if observer.Calls != 2 {
		t.Fatal("an idle pass took an observation")
	}
}

func TestEnginePlacementMissingProofDoesNotSpendOtherHostRetry(t *testing.T) {
	rig := prepareOtherHostRetry(t, &otherHostBoxes{})
	if b := rig.pass(); b.State != contract.BoxPending {
		t.Fatalf("retry: %+v", b)
	}
	observer := storetest.EngineObserver(t, rig.st, "spare")
	if b := rig.pass(); b.State != contract.BoxPending || b.Host != "" {
		t.Fatalf("retry spent while proof unavailable: %+v", b)
	}
	rig.r.SetPlacementObserver(observer)
	if b := rig.pass(); b.Host != "spare" || b.Image != "alternate-image" || observer.Calls != 1 {
		t.Fatalf("retry after observation: %+v, calls %d", b, observer.Calls)
	}
}

func TestEnginePlacementBusyConsumerYieldsOnNextCollision(t *testing.T) {
	rig := newHostRig(t)
	observer := storetest.EngineObserver(t, rig.st, "h")
	rig.r.SetPlacementObserver(observer)
	observe := func(c PlacementConsumer) bool {
		return rig.r.ObservePlacement(rig.ctx, c, func(context.Context, box.Host) bool { return true }) != nil
	}
	for range 3 {
		started, release := make(chan struct{}), make(chan struct{})
		observer.During = func() { close(started); <-release }
		done := make(chan bool, 1)
		go func() { done <- observe(sessionPlacement) }()
		select {
		case <-started:
		case <-done:
			t.Fatal("session did not get a turn")
		}
		// No other caller may queue behind the scan or borrow its receipt.
		if observe(RunPlacement) || observe(ReplacementPlacement) {
			t.Fatal("overlapping scans")
		}
		close(release)
		if !<-done {
			t.Fatal("session inspection failed")
		}
		observer.During = nil
		rig.now = rig.now.Add(placementInterval)
		if observe(sessionPlacement) || !observe(RunPlacement) || !observe(ReplacementPlacement) {
			t.Fatal("collision losers did not get their turns")
		}
		rig.now = rig.now.Add(placementInterval)
	}
	if !observe(sessionPlacement) {
		t.Fatal("session still waiting")
	}
	// Explicit work that doesn't collide isn't held to a periodic clock.
	if !observe(ReplacementPlacement) {
		t.Fatal("explicit attempt inherited the session cooldown")
	}
	if !observe(ReplacementPlacement) {
		t.Fatal("explicit retry inherited a cooldown")
	}
	// A caller who does not come back cannot reserve the slot indefinitely.
	observer.During = func() {
		if observe(ReplacementPlacement) {
			t.Fatal("overlapping replacement")
		}
	}
	if !observe(RunPlacement) {
		t.Fatal("Run still waiting")
	}
	observer.During = nil
	rig.now = rig.now.Add(2 * placementInterval)
	if !observe(sessionPlacement) {
		t.Fatal("absent replacement held the slot")
	}
}

func TestEnginePlacementReportsCapacityForPinnedWake(t *testing.T) {
	rig := newHostRig(t)
	observer := storetest.EngineObserver(t, rig.st, "h")
	rig.r.SetPlacementObserver(observer)
	rig.r.hosts["h"] = 4 // Hold host steps so the test sees the admission decision.
	// 38 GiB reserved against a 39.79 GiB cap. The wake needs another 4 GiB.
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE agy_cutover SET state='isolated';
 UPDATE hosts SET cpus=19,mem_bytes=28481040384;
 UPDATE boxes SET state='pending',want='run',size='small',slice='old',reason='no-ready-host';
 INSERT INTO sessions(id,room,parent,name,profile,state,goal,created_at) VALUES
 ('one','r','s','one','p','open','',2),('two','r','s','two','p','open','',3),
 ('three','r','s','three','p','open','',4),('four','r','s','four','p','open','',5);
 INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at,want) VALUES
 ('one','one','h','image','large','ready','','',2,2,'run'),
 ('two','two','h','image','small','ready','','',3,3,'run'),
 ('three','three','h','image','agent','ready','','',4,4,'run'),
 ('four','four','h','image','large','ready','','',5,5,'run')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if b := rig.pass(); b.State != contract.BoxPending || b.Reason != string(box.PendingMemory) || observer.Calls != 0 {
		t.Fatalf("capacity wait: %+v, observations %d", b, observer.Calls)
	}
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE boxes SET state='stopped',want='stop' WHERE id='two'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if b := rig.pass(); b.State != contract.BoxStarting || b.Host != "h" || observer.Calls != 1 {
		t.Fatalf("wake after capacity returned: %+v, observations %d", b, observer.Calls)
	}
}
