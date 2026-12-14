package engine

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// A lifecycle stop can belong to a superseded host epoch. Before reusing the
// same session, prove a retaining stop on its exact allocation and replace the
// listener while all box RPCs are fenced. No proof survives an engine restart.
type standingBoxRuntime interface {
	FenceBox(contract.BoxID) (func(bool), bool)
	RearmStandingBox(context.Context, store.RetainedAllocation, contract.BoxID, contract.SessionID, contract.RoomID) (current func() bool, err error)
}

type standingBoxSnapshot struct {
	id                                 contract.BoxID
	room                               contract.RoomID
	allocation                         store.RetainedAllocation
	created, updated, launch, creation int64
	image, harness, state, outcome     string
}

// Read the same proof before host I/O and in the write that advances the cycle.
// A prior failed placement can still hold a runnable box. Never ignore its debt.
func stoppedStandingBox(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, lead contract.SessionID, cycle int64) (standingBoxSnapshot, error) {
	var p standingBoxSnapshot
	a := &p.allocation
	err := q.QueryRowContext(ctx, `SELECT b.id,s.room,b.host,b.slice,reg.id,reg.ssh,b.created_at,b.updated_at,b.launch_gen,b.create_generation,b.image,b.harness,t.state,c.state
 FROM standing_tasks t JOIN task_cycles c ON c.lead=t.lead
 JOIN sessions s ON s.id=t.lead AND s.room=c.room JOIN rooms r ON r.id=s.room
 JOIN boxes b ON b.session=s.id JOIN hosts h ON h.name=b.host
 JOIN host_registrations reg ON reg.host=b.host AND reg.ssh=h.ssh AND reg.closed_at=0
 WHERE t.lead=? AND t.cycle=? AND t.state IN ('settling','suspended') AND c.state!='running'
 AND s.state='open' AND s.closed_at IS NULL AND r.state='open' AND s.shell_jobs=0
 AND b.state='stopped' AND b.want='stop' AND h.state='ready' AND NOT h.exec_only AND h.ssh!=''
 AND NOT EXISTS(SELECT 1 FROM room_leftovers WHERE box=b.id)
 AND NOT EXISTS(SELECT 1 FROM retained_boxes WHERE box=b.id)
 AND NOT EXISTS(SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM runtime_workers WHERE session=s.id)
 AND NOT EXISTS(SELECT 1 FROM session_conversations WHERE session=s.id)
 AND NOT EXISTS(SELECT 1 FROM session_handoffs WHERE session=s.id)`, lead, cycle).Scan(
		&p.id, &p.room, &a.Host, &a.Slice, &a.Registration, &a.SSH, &p.created, &p.updated, &p.launch, &p.creation, &p.image, &p.harness, &p.state, &p.outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return p, errors.New("the standing task needs a stopped box on its registered host with no outstanding work or prior allocations")
	}
	return p, err
}

// The caller must run recheck in the final cycle write and release after that
// write returns (commit or rollback). Never hold a store write during host I/O.
func (s *Service) fenceStandingBox(ctx context.Context, lead contract.SessionID, cycle int64) (release func(), recheck func(*sql.Tx) error, err error) {
	runtime, ok := s.boxes.(standingBoxRuntime)
	if !ok {
		return nil, nil, errors.New("runtime cannot confirm a standing task stop")
	}
	p, err := stoppedStandingBox(ctx, s.store.Read(), lead, cycle)
	if err != nil {
		return nil, nil, err
	}
	old := box.Box{ID: p.id, Host: p.allocation.Host, Session: lead, Room: p.room, State: contract.BoxStopped}
	resume, claimed, err := s.reconciler.QuiesceRestart(ctx, old)
	if err != nil {
		return nil, nil, err
	}
	if !claimed {
		return nil, nil, errors.New("the standing task box is changing")
	}
	finish, ok := runtime.FenceBox(p.id)
	if !ok {
		resume()
		return nil, nil, errors.New("the standing task box still has requests in flight")
	}
	_, unpin, err := s.store.BoxCutover(ctx)
	if err != nil {
		finish(false)
		resume()
		return nil, nil, err
	}
	unlock := func() {
		unpin()
		finish(false) // The old listener was replaced, but the box ID stays in use.
		resume()
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	check := func(current standingBoxSnapshot, err error) error {
		if err == nil && current != p {
			return errors.New("the standing task or its box changed during the stop")
		}
		return err
	}
	if err := check(stoppedStandingBox(ctx, s.store.Read(), lead, cycle)); err != nil {
		return nil, nil, err
	}
	if s.OpenTerminal(lead) || s.Connected(lead) || s.computePending(lead) != 0 {
		return nil, nil, errors.New("the standing task still has a terminal, box connection or compute call")
	}
	if handle, ok := s.lookupSession(lead); ok {
		link := handle.Runtime()
		handle.Unlock()
		if link != nil {
			select {
			case <-link.Done:
			default:
				return nil, nil, errors.New("the standing task still has a provider link")
			}
		}
	}
	current, err := runtime.RearmStandingBox(ctx, p.allocation, p.id, lead, p.room)
	if err != nil {
		return nil, nil, err
	}
	return unlock, func(tx *sql.Tx) error {
		if !current() {
			return errors.New("the standing task connection changed during the stop")
		}
		return check(stoppedStandingBox(ctx, tx, lead, cycle))
	}, nil
}
