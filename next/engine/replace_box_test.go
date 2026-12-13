package engine

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type retainingBoxes struct {
	fakeBoxes
	fenced, retired bool
	stops           []contract.HostName
	onStop          func(contract.HostName) error
}

func (b *retainingBoxes) FenceBox(contract.BoxID) (func(bool), bool) {
	b.fenced = true
	return func(commit bool) { b.fenced, b.retired = false, commit }, true
}
func (b *retainingBoxes) RetainBox(_ context.Context, allocation store.RetainedAllocation, _ contract.BoxID) error {
	host := allocation.Host
	if !b.fenced {
		return errors.New("old requests not fenced")
	}
	b.stops = append(b.stops, host)
	return b.onStop(host)
}

func TestReplacementJoinsLifecycleAndRequiresEveryStop(t *testing.T) {
	for _, state := range []contract.BoxState{contract.BoxStopped, contract.BoxLost, contract.BoxFailed} {
		t.Run(string(state), func(t *testing.T) {
			s, room, id, ctx := setup(t)
			runtime := &retainingBoxes{}
			s.boxes = runtime
			resetLifecycle(s)
			session, err := s.store.Session(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.store.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('new','','ready',8,8589934592,107374182400,0),('prior','','ready',8,8589934592,107374182400,0);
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
