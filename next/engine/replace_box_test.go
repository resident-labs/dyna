package engine

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

type retainingBoxes struct {
	fakeBoxes
	fenced, retired bool
	stops           []contract.HostName
	onStop          func(contract.HostName) error
	onProof         func(contract.HostName, box.AgyAdmission) bool
	store           *store.Store
}

func (b *retainingBoxes) FenceBox(contract.BoxID) (func(bool), bool) {
	b.fenced = true
	return func(commit bool) { b.fenced, b.retired = false, commit }, true
}

func (b *retainingBoxes) AgyPlaceable(ctx context.Context, host contract.HostName) (box.AgyAdmission, error) {
	a, _, err := b.store.AgyAdmission(ctx, host, false)
	if err == nil && b.onProof != nil && !b.onProof(host, a) {
		return box.AgyAdmission{}, errors.New("target unproven")
	}
	return a, err
}

func (b *retainingBoxes) RetainBox(_ context.Context, allocation store.RetainedAllocation, _ contract.BoxID) error {
	host := allocation.Host
	if !b.fenced {
		return errors.New("old requests not fenced")
	}
	b.stops = append(b.stops, host)
	return b.onStop(host)
}

func TestReplacementOnlyOwnerCarriesStoppedAgyMarkerToPiG(t *testing.T) {
	s, room, id, ctx := setup(t)
	runtime := &retainingBoxes{store: s.store, onStop: func(contract.HostName) error { return nil }}
	s.boxes = runtime
	resetLifecycle(s)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('new','user@new','ready',8,8589934592,107374182400,0); UPDATE boxes SET state='stopped',harness='agy',launch_gen=2 WHERE session=?1; UPDATE sessions SET handoff=7 WHERE id=?1`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	session, err := s.store.Session(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.store.Box(ctx, session.Box)
	if err != nil {
		t.Fatal(err)
	}
	notice, _ := s.engineEvent(room, contract.SessionRestarted{Session: id})
	replace := func(caller contract.Principal) (bool, *contract.Error) {
		event, _ := s.event(room, caller, contract.BoxChanged{})
		return s.replaceBox(ctx, old, "fresh", "new", event, notice)
	}
	if ok, p := replace(contract.Principal{Kind: contract.PrincipalSession, Session: "root"}); ok || p == nil || p.Code != contract.ErrForbidden || len(runtime.stops) != 0 {
		t.Fatalf("room root: %v %+v stops=%v", ok, p, runtime.stops)
	}
	if ok, p := replace(contract.Principal{Kind: contract.PrincipalOwner}); !ok || p != nil {
		t.Fatalf("owner: %v %+v", ok, p)
	}
	current, err := s.store.Session(ctx, id)
	if err != nil || current.Box != "fresh" || current.HandoffGen != 7 || !current.Handoff {
		t.Fatalf("fresh session: %+v %v", current, err)
	}
	if fence, err := s.store.HandoffFence(ctx, id); err != nil || fence != 7 {
		t.Fatalf("fence %d %v", fence, err)
	}
	passLifecycle(t, s, ctx)
	hello, problem := s.BoxHello(ctx, boxCaller(id), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: 7})
	if problem != nil || hello.Harness != contract.HarnessPig || !hello.Handoff || hello.HandoffGen != "7" {
		t.Fatalf("first hello: harness=%s handoff=%v generation=%q problem=%v", hello.Harness, hello.Handoff, hello.HandoffGen, problem)
	}
}

func TestReplacementJoinsLifecycleAndRequiresEveryStop(t *testing.T) {
	for _, state := range []contract.BoxState{contract.BoxStopped, contract.BoxLost, contract.BoxFailed} {
		t.Run(string(state), func(t *testing.T) {
			s, room, id, ctx := setup(t)
			runtime := &retainingBoxes{store: s.store}
			s.boxes = runtime
			resetLifecycle(s)
			session, err := s.store.Session(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.store.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('new','user@new','ready',8,8589934592,107374182400,0),('prior','','ready',8,8589934592,107374182400,0);
    INSERT INTO room_leftovers(host,room,box,slice) VALUES('prior',?1,?2,'');UPDATE boxes SET state=?3,want='run' WHERE id=?2`, room, session.Box, state)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			old, err := s.store.Box(ctx, session.Box)
			if err != nil {
				t.Fatal(err)
			}
			event, _ := s.event(room, contract.Principal{Kind: contract.PrincipalOwner}, contract.BoxChanged{})
			notice, _ := s.engineEvent(room, contract.SessionRestarted{Session: id})
			replace := func() (bool, *contract.Error) { return s.replaceBox(ctx, old, "fresh", "new", event, notice) }
			runtime.onStop = func(host contract.HostName) error {
				if host == "prior" {
					return errors.New("unconfirmed stop")
				}
				// A concurrent request cannot pass the lifecycle claim, and a pass
				// cannot re-admit a stopped source while the remote stop is in flight.
				if ok, problem := replace(); ok || problem != nil {
					t.Fatalf("duplicate: %v %+v", ok, problem)
				}
				passLifecycle(t, s, ctx)
				if b, err := s.store.Box(ctx, old.ID); err != nil || b.State != old.State {
					t.Fatalf("admitted old box: %+v %v", b, err)
				}
				return nil
			}
			if ok, p := replace(); ok || p == nil || p.Code != contract.ErrUnavailable || runtime.fenced || runtime.retired || !slices.Equal(runtime.stops, []contract.HostName{"host", "prior"}) {
				t.Fatalf("uncertain stop: %v %+v %+v old=%+v", ok, p, runtime, old)
			}
			if _, err := s.store.Box(ctx, "fresh"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("binding changed after uncertain stop: %v", err)
			}
			runtime.onStop = func(contract.HostName) error { return nil }
			if ok, p := replace(); !ok || p != nil || !runtime.retired || runtime.fenced {
				t.Fatalf("retry: %v %+v %+v", ok, p, runtime)
			}
			passLifecycle(t, s, ctx)
			fresh, err := s.store.Box(ctx, "fresh")
			if err != nil || fresh.Host != "new" || fresh.State != contract.BoxStarting || fresh.Session != old.Session {
				t.Fatalf("admission: %+v %v", fresh, err)
			}
			if _, err := s.store.TransitionBox(ctx, old, contract.BoxReady, "", event); old.State == contract.BoxLost && err == nil {
				t.Fatal("late old hello won")
			}
			if _, err := s.store.Box(ctx, old.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("old box: %v", err)
			}
		})
	}
}

// The target has to be eligible before even the first retaining stop. A
// connection that loses proof while the old host answers cannot inherit the
// session, even if its SQL host row and the previous heartbeat still look fine.
func TestReplacementRequiresTargetProofBeforeStopAndAtCommit(t *testing.T) {
	s, room, id, ctx := setup(t)
	runtime := &retainingBoxes{store: s.store}
	s.boxes = runtime
	resetLifecycle(s)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('new','user@new','ready',8,8589934592,107374182400,0); UPDATE boxes SET state='stopped' WHERE session=?`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	session, err := s.store.Session(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.store.Box(ctx, session.Box)
	if err != nil {
		t.Fatal(err)
	}
	event, _ := s.event(room, contract.Principal{Kind: contract.PrincipalOwner}, contract.BoxChanged{})
	notice, _ := s.engineEvent(room, contract.SessionRestarted{Session: id})
	replace := func() (bool, *contract.Error) { return s.replaceBox(ctx, old, "fresh", "new", event, notice) }
	held := storetest.BeginAgyCutover(t, s.store)
	proven := false
	runtime.onStop = func(contract.HostName) error { proven = false; return nil }
	runtime.onProof = func(host contract.HostName, a box.AgyAdmission) bool {
		if host != "new" || a.Registration == 0 || a.Destination != "user@new" || a.Cutover != held.ID {
			t.Errorf("wrong target proof: %s %+v", host, a)
		}
		return proven
	}
	for wantStops := 0; wantStops < 2; wantStops++ {
		proven = wantStops != 0
		ok, p := replace()
		if ok || p == nil || p.Code != contract.ErrConflict || len(runtime.stops) != wantStops || runtime.fenced || runtime.retired {
			t.Fatalf("unproven target: %v %+v stops=%v", ok, p, runtime.stops)
		}
		if b, err := s.store.Box(ctx, old.ID); err != nil || b.Session != id {
			t.Fatalf("binding lost: %+v %v", b, err)
		}
	}
	proven = true
	runtime.onStop = func(contract.HostName) error { return nil }
	if ok, p := replace(); !ok || p != nil {
		t.Fatalf("proven target: %v %+v", ok, p)
	}
}

func TestEnginePlacementReplacementKeepsOneProofAcrossStops(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		s, room, id, ctx := setup(t)
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('new','user@new','ready',8,8589934592,107374182400,0);UPDATE boxes SET state='stopped' WHERE session=?`, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		session, err := s.store.Session(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		old, err := s.store.Box(ctx, session.Box)
		if err != nil {
			t.Fatal(err)
		}
		event, _ := s.event(room, contract.Principal{Kind: contract.PrincipalOwner}, contract.BoxChanged{})
		notice, _ := s.engineEvent(room, contract.SessionRestarted{Session: id})
		observer := storetest.EngineObserver(t, s.store, "new")
		current := true
		observer.Current = func() bool { return current }
		runtime := &retainingBoxes{store: s.store, onStop: func(contract.HostName) error { current = !revoke; return nil }}
		s.boxes = runtime
		resetLifecycle(s)
		replace := func() (bool, *contract.Error) { return s.replaceBox(ctx, old, "fresh", "new", event, notice) }
		if ok, p := replace(); ok || p == nil || len(runtime.stops) > 0 {
			t.Fatalf("unproven target touched source: %t %+v %+v", ok, p, runtime.stops)
		}
		s.reconciler.SetPlacementObserver(observer)
		ok, p := replace()
		if ok == revoke || (p != nil) != revoke || len(runtime.stops) != 1 || observer.Calls != 1 {
			t.Fatalf("revoke %t: %t %+v, stops %v, observations %d", revoke, ok, p, runtime.stops, observer.Calls)
		}
		if revoke {
			if b, err := s.store.Box(ctx, old.ID); err != nil || b.Session != id {
				t.Fatalf("old binding: %+v %v", b, err)
			}
		}
	}
}

func TestRetiredAgyTurnNeedsStopAndOwnerReplacement(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := startOn(t, s, room, "legacy", "other", "hermeslab")
	sqlExec(t, s.store, "UPDATE hosts SET ssh='user@host' WHERE name='host'")
	readySession(t, s, sid)
	wakeSession(t, s, ctx, room, sid)
	start, _ := s.engineEvent(room, contract.TurnStarted{})
	plan := store.ConversationPlan{Binding: store.ConversationBinding{Harness: contract.HarnessAgy, Model: contract.ModelChoice{ID: "gemini"}}}
	if d, err := s.store.DispatchConversation(ctx, sid, "old", start, false, false, plan); err != nil || d.Turn != "old" {
		t.Fatal(d, err)
	}
	// A local turn and its box survived the upgrade. No old process has
	// acknowledged stopping, and the pending owner post is separate work.
	sqlExec(t, s.store, `UPDATE sessions SET profile='gem' WHERE id=?1; UPDATE boxes SET state='stopped',harness='agy',agy=1,host='hermeslab',image='old' WHERE session=?1`, sid)
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); p != nil {
		t.Fatal(p)
	}
	post, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: sid}, Text: "new work"})
	if p != nil {
		t.Fatal(p)
	}
	gen := launchGen(t, s, sid)
	if hello, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: gen}); p == nil || p.Code != contract.ErrConflict || hello.Harness != "" {
		t.Fatal("reopened without replacement", hello, p)
	}
	passLifecycle(t, s, ctx)
	if state := stateOf(t, s, ctx, sid); state != contract.BoxStopped {
		t.Fatal(state)
	}
	session, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &retainingBoxes{store: s.store, onStop: func(contract.HostName) error { return errors.New("unconfirmed") }}
	s.boxes = runtime
	resetLifecycle(s)
	replace := func(caller contract.Principal) *contract.Error {
		t.Helper()
		old, err := s.store.Box(ctx, session.Box)
		if err != nil {
			t.Fatal(err)
		}
		event, _ := s.event(room, caller, contract.BoxChanged{})
		notice, _ := s.engineEvent(room, contract.SessionRestarted{Session: sid})
		ok, p := s.replaceBox(ctx, old, "fresh", "host", event, notice)
		if ok != (p == nil) {
			t.Fatal(ok, p)
		}
		return p
	}
	if p := replace(owner); p == nil || p.Message != store.ErrReplacementStop.Error() {
		t.Fatal("missing stop", p)
	}
	if _, p := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid}); p != nil {
		t.Fatal(p)
	}
	if p := replace(boxCaller("room-root")); p == nil || p.Code != contract.ErrForbidden || len(runtime.stops) != 0 {
		t.Fatal("non-owner", p, runtime.stops)
	}
	if p := replace(owner); p == nil || p.Code != contract.ErrUnavailable {
		t.Fatal("no stop proof", p)
	}
	if old, err := s.store.StopRequested(ctx, sid); err != nil || old != "old" {
		t.Fatal("settled prematurely", old, err)
	}
	runtime.onStop = func(contract.HostName) error { return nil }
	if p := replace(owner); p != nil {
		t.Fatal(p)
	}
	if rows(t, s.store, "SELECT count(*) FROM turns WHERE id='old' AND ended_at IS NOT NULL AND outcome='stopped'") != 1 || rows(t, s.store, "SELECT count(*) FROM events WHERE type='turn.ended' AND json_extract(body,'$.turn')='old' AND json_extract(body,'$.cause')=?", contract.CauseInterrupted) != 1 {
		t.Fatal("not interrupted")
	}
	passLifecycle(t, s, ctx)
	if hello, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: gen}); p != nil || hello.Harness != contract.HarnessPig {
		t.Fatal(hello, p)
	}
	event, _ := s.engineEvent(room, contract.TurnStarted{})
	event.Time = event.Time.Add(time.Second)
	d, err := s.dispatchConversation(ctx, sid, "new", event, true, false, "")
	if err != nil || d.Turn != "new" || d.Conversation.Model.ID != "m" || !slices.ContainsFunc(d.Inputs, func(i store.FeedInput) bool { return i.Seq == contract.DeliverySeq(post.Seq) && !i.Consumed }) {
		t.Fatalf("new PiG turn: %+v %v", d, err)
	}
}
