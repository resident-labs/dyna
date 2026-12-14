package lifecycle

import (
	"database/sql"
	"testing"
	"time"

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
		if p := r.ObservePlacement(rig.ctx, func(contract.HostName) bool { return true }); p != nil {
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
