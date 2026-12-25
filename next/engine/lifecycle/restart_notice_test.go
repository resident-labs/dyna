package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// restartedBoxes is a host whose container is stopped, and whose current image is a new one when image says so.
type restartedBoxes struct {
	runningBoxes
	image    string
	startErr error
}

func (b restartedBoxes) Start(context.Context, contract.BoxID) error { return b.startErr }

func (restartedBoxes) Inspect(context.Context, contract.BoxID) (box.ContainerStatus, bool, error) {
	return box.ContainerStatus{}, true, nil
}
func (b restartedBoxes) CurrentImage(context.Context, contract.SessionID, contract.HostName, string) (box.Image, error) {
	return box.Image{Tag: b.image}, nil
}

// notices reads the restart notices stored for session s, each with whether it wakes.
func (rig *hostRig) notices() (wakes []bool) {
	rig.t.Helper()
	rows, err := rig.st.Read().QueryContext(rig.ctx, `SELECT d.wake FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id='s' AND e.type='session.restarted' ORDER BY d.seq`)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var wake bool
		if err := rows.Scan(&wake); err != nil {
			rig.t.Fatal(err)
		}
		wakes = append(wakes, wake)
	}
	return wakes
}

// stop leaves the box of s stopped and meant to run, as after a host reboot, with a step left on its list if unfinished is set.
func (rig *hostRig) stop(unfinished bool, reason string) {
	rig.t.Helper()
	q := `UPDATE boxes SET state='stopped',want='run',reason='` + reason + `' WHERE id='b'`
	if unfinished {
		q += `;INSERT INTO todos(session,steps) VALUES('s','[{"text":"g","state":"open"}]')`
	}
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q); return err }); err != nil {
		rig.t.Fatal(err)
	}
}

// An idle box that restarts on a new image tells its session, and the notice starts a turn only when its list has
// steps left.
func TestImageUpdateRecreateWakesOnlyForAnUnfinishedList(t *testing.T) {
	for _, unfinished := range []bool{true, false} {
		rig := newHostRig(t)
		rig.r.boxes = restartedBoxes{image: "new"}
		rig.stop(unfinished, "")
		rig.pass()
		wakes := rig.notices()
		if len(wakes) != 1 || wakes[0] != unfinished {
			t.Errorf("unfinished %v: notices wake %v", unfinished, wakes)
		}
	}
}

// A box that stopped and starts again on the same image, as after a host reboot, tells its session the same way.
func TestRestartAfterStopWakesOnlyForAnUnfinishedList(t *testing.T) {
	for _, unfinished := range []bool{true, false} {
		rig := newHostRig(t)
		rig.r.boxes = restartedBoxes{image: "image"}
		rig.stop(unfinished, containerStoppedReason)
		rig.pass()
		wakes := rig.notices()
		if len(wakes) != 1 || wakes[0] != unfinished {
			t.Errorf("unfinished %v: notices wake %v", unfinished, wakes)
		}
	}
}

// A box stopped for being quiet that starts again for a wake is not a restart to tell about: the wake is the news.
func TestStartAfterQuietStopSaysNothing(t *testing.T) {
	rig := newHostRig(t)
	rig.r.boxes = restartedBoxes{image: "image"}
	rig.stop(true, "")
	rig.pass()
	if wakes := rig.notices(); len(wakes) != 0 {
		t.Fatalf("notices %v", wakes)
	}
}

// One box start wakes its session once, however often the same restart is reported.
func TestOneWakePerBoxStart(t *testing.T) {
	rig := newHostRig(t)
	rig.stop(true, "")
	for i := range 2 {
		event, err := rig.r.event("r", contract.Principal{Kind: contract.PrincipalEngine}, contract.SessionRestarted{Session: "s", Stopped: true, ClientID: "box-restart:b:1"})
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.NoticeRestarted(rig.ctx, event); err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	if wakes := rig.notices(); len(wakes) != 1 || !wakes[0] {
		t.Fatalf("notices %v", wakes)
	}
}

// A start that works uses up the reason the box was found stopped, so the reason does not outlast the start into later states or
// tell the session again.
func TestStartClearsTheStoppedReasonAndTellsOnce(t *testing.T) {
	rig := newHostRig(t)
	rig.r.boxes = restartedBoxes{image: "image"}
	rig.stop(true, containerStoppedReason)
	if b := rig.pass(); b.Reason != "" {
		t.Fatalf("reason after the start %q", b.Reason)
	}
	rig.stop(false, "")
	rig.pass()
	if wakes := rig.notices(); len(wakes) != 1 {
		t.Fatalf("notices %v", wakes)
	}
}

// A start that fails again tells nothing and keeps the reason, so the start that works tells once.
func TestFailedStartTellsNothingUntilOneWorks(t *testing.T) {
	rig := newHostRig(t)
	rig.r.boxes = restartedBoxes{image: "image", startErr: errors.New("no")}
	rig.stop(true, containerStoppedReason)
	if b := rig.pass(); b.State != contract.BoxStopped || b.Reason != containerStoppedReason {
		t.Fatalf("after the failed start: %s %q", b.State, b.Reason)
	}
	if wakes := rig.notices(); len(wakes) != 0 {
		t.Fatalf("notices after a failed start %v", wakes)
	}
	rig.r.boxes = restartedBoxes{image: "image"}
	rig.now = rig.now.Add(time.Hour)
	rig.pass()
	if wakes := rig.notices(); len(wakes) != 1 || !wakes[0] {
		t.Fatalf("notices after the start that worked %v", wakes)
	}
}

// The same image update reported twice, as when the box is put back on the old image and recreated again, wakes once.
func TestImageUpdateReportedTwiceWakesOnce(t *testing.T) {
	rig := newHostRig(t)
	rig.r.boxes = restartedBoxes{image: "new"}
	rig.stop(true, "")
	rig.pass()
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE boxes SET state='stopped',image='image',want='run',due_at=0 WHERE id='b'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rig.pass()
	if wakes := rig.notices(); len(wakes) != 1 || !wakes[0] {
		t.Fatalf("notices %v", wakes)
	}
}

// A stale image found on a box that was stopped tells of the image, and leaves no stopped reason to tell of a later start.
func TestStaleImageRecreateClearsTheStoppedReason(t *testing.T) {
	rig := newHostRig(t)
	rig.r.boxes = restartedBoxes{image: "new"}
	rig.stop(true, containerStoppedReason)
	if b := rig.pass(); b.Reason != "" {
		t.Fatalf("reason %q", b.Reason)
	}
}

type binaryStaleView struct{ *channelView }

func (binaryStaleView) Stale(contract.SessionID) bool { return true }

type binaryStaleBoxes struct {
	restartedBoxes
	recreated, stopped int
}

func (*binaryStaleBoxes) Inspect(context.Context, contract.BoxID) (box.ContainerStatus, bool, error) {
	return box.ContainerStatus{StaleLayout: true, Binary: "old"}, true, nil
}
func (b *binaryStaleBoxes) Recreate(context.Context, BoxSpec, string) error {
	b.recreated++
	return nil
}
func (b *binaryStaleBoxes) Stop(context.Context, contract.BoxID) error { b.stopped++; return nil }

func TestStaleBinaryPinWaitsForTheTurnThenUsesExistingRecreation(t *testing.T) {
	rig := newHostRig(t)
	runtime := &binaryStaleBoxes{restartedBoxes: restartedBoxes{image: "image"}}
	rig.r.boxes = runtime
	rig.r.view = binaryStaleView{rig.view}
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('active','s',?,'','m',0,0,0,0)", rig.now.UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if after := rig.pass(); after.State != contract.BoxReady || runtime.stopped != 0 || runtime.recreated != 0 {
		t.Fatalf("stale pin interrupted an active turn: %+v, stops=%d recreates=%d", after, runtime.stopped, runtime.recreated)
	}
	if err := rig.st.Write(rig.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE turns SET ended_at=?,outcome='completed' WHERE id='active'", rig.now.UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if after := rig.pass(); after.State != contract.BoxStopped || runtime.recreated != 0 {
		t.Fatalf("idle stale pin did not stop without premature recreation: %+v, recreates=%d", after, runtime.recreated)
	}
	// The next ordinary wake requests a start, which already owns stale-layout recreation.
	rig.stop(false, "")
	after := rig.pass()
	if runtime.stopped != 1 || runtime.recreated != 1 || after.State != contract.BoxStarting || after.Image != "image" {
		t.Fatalf("stale binary did not use the normal stop/recreate point: %+v, stops=%d recreates=%d", after, runtime.stopped, runtime.recreated)
	}
}
