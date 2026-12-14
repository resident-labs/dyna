package engine

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// A lifecycle stop can belong to a superseded host epoch. Before reusing the
// same session, prove a retaining stop on its exact allocation and replace the
// listener while all box RPCs are fenced. An interrupted stop must be proved again.
type standingBoxRuntime interface {
	FenceBox(contract.BoxID) (func(bool), bool)
	RearmStandingBox(context.Context, store.RetainedAllocation, contract.BoxID, contract.SessionID, contract.RoomID) (current func() bool, err error)
}

// Recheck the allocation after quiescing launches and again in the store
// commit. Keep both fences through that commit, never a writer over host I/O.
func (s *Service) fenceStandingBox(ctx context.Context, key store.Settlement) error {
	lead := key.Lead
	runtime, ok := s.boxes.(standingBoxRuntime)
	if !ok {
		return errors.New("runtime cannot confirm a standing task stop")
	}
	p, err := s.store.StoppedStandingBox(ctx, key)
	if err != nil {
		return err
	}
	old := box.Box{ID: p.ID, Host: p.Allocation.Host, Session: lead, Room: p.Room, State: contract.BoxStopped}
	resume, claimed, err := s.reconciler.QuiesceRestart(ctx, old)
	if err != nil {
		return err
	}
	if !claimed {
		return errors.New("the standing task box is changing")
	}
	defer resume()
	finish, ok := runtime.FenceBox(p.ID)
	if !ok {
		return errors.New("the standing task box still has requests in flight")
	}
	defer finish(false) // The listener changes but the box ID stays in use.
	_, unpin, err := s.store.BoxCutover(ctx)
	if err != nil {
		return err
	}
	defer unpin()
	if snapshot, err := s.store.StoppedStandingBox(ctx, key); err != nil {
		return err
	} else if snapshot != p {
		return errors.New("the standing box changed before the stop")
	}
	if s.OpenTerminal(lead) || s.Connected(lead) || s.computePending(lead) != 0 {
		return errors.New("the standing task still has a terminal, box connection or compute call")
	}
	if handle, ok := s.lookupSession(lead); ok {
		link := handle.Runtime()
		handle.Unlock()
		if link != nil {
			select {
			case <-link.Done:
			default:
				return errors.New("the standing task still has a provider link")
			}
		}
	}
	current, err := runtime.RearmStandingBox(ctx, p.Allocation, p.ID, lead, p.Room)
	if err != nil {
		return err
	}
	return s.store.RearmStanding(ctx, p, current)
}
