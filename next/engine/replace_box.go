package engine

import (
	"context"
	"fmt"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/lifecycle"
	"github.com/resident-labs/dyna/engine/store"
)

type boxRetainer interface {
	AgyPlaceable(context.Context, contract.HostName) (box.AgyAdmission, error)
	FenceBox(contract.BoxID) (finish func(committed bool), ok bool)
	RetainBox(context.Context, store.RetainedAllocation, contract.BoxID) error
}

func replacementProblem(err error) *contract.Error {
	switch err {
	case nil:
		return nil
	case store.ErrReplacementStop, store.ErrReplacementRuntime, store.ErrReplacementBusy, store.ErrReplacementLegacy, store.ErrReplacementHost, store.ErrReplacementSource:
		return &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
	default:
		return failure(err)
	}
}

// replaceBox shares the caller's restart claim. QuiesceRestart joins workers and
// keeps admission and cleanup off the old ID. The socket fence also excludes
// reconnects, Git and other session-authorized requests during the host stop.
func (s *Service) replaceBox(ctx context.Context, old box.Box, fresh contract.BoxID, host contract.HostName, event, notice contract.Event) (bool, *contract.Error) {
	runtime, ok := s.boxes.(boxRetainer)
	if !ok {
		return false, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime cannot fence the old box"}
	}
	release, claimed, err := s.reconciler.QuiesceRestart(ctx, old)
	if err != nil || !claimed {
		return false, replacementProblem(err)
	}
	defer release()
	finish, ok := runtime.FenceBox(old.ID)
	if !ok {
		return false, &contract.Error{Code: contract.ErrConflict, Message: "the old box is still connected or has requests in flight; retry once it is idle"}
	}
	var committed bool
	defer func() { finish(committed) }()
	if s.Connected(old.Session) || s.OpenTerminal(old.Session) {
		return false, replacementProblem(store.ErrReplacementBusy)
	}
	// Prove the prospective engine target before taking even the inventory
	// lease. The plan below must name the same admission as this observation.
	proof := s.reconciler.ObservePlacement(ctx, lifecycle.ReplacementPlacement, func(_ context.Context, h box.Host) bool { return h.Name == host })
	// Keep the namespace inventory stable across the retaining stop and commit.
	_, releaseInventory, err := s.store.BoxCutover(ctx)
	if err != nil {
		return false, failure(err)
	}
	defer releaseInventory()
	plan, ok, err := s.store.PlanBoxReplacement(ctx, old, host)
	if err != nil || !ok {
		return false, replacementProblem(err)
	}
	// A stopped agy box may owe its next PiG launch a generation, not a
	// summary. Only the owner may choose a fresh workspace in its place.
	if plan.Handoff != 0 && event.From.Kind != contract.PrincipalOwner {
		return false, forbidden()
	}
	if s.AgyProfile(plan.Profile) {
		return false, replacementProblem(store.ErrReplacementLegacy)
	}
	// Check before touching the source, and again after the old host answers.
	// The writer rechecks the same admission without taking a driver lock or
	// making any physical checks inside the transaction.
	heldEngine := plan.TargetAdmission.Engine && plan.TargetAdmission.Cutover != ""
	if heldEngine {
		plan.Placement = proof
	}
	checkTarget := func() *contract.Error {
		if heldEngine {
			if p := plan.Placement; p.Matches(host, plan.TargetAdmission) {
				if ok, err := s.store.CheckEnginePlacement(ctx, p); err != nil {
					return failure(err)
				} else if ok {
					return nil
				}
			}
		} else if a, err := runtime.AgyPlaceable(ctx, host); err == nil && a.Equal(plan.TargetAdmission) {
			return nil
		}
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("host %s has no current placement proof; retry once the host is verified", host)}
	}
	if problem := checkTarget(); problem != nil {
		return false, problem
	}
	for _, a := range plan.Allocations {
		if err := runtime.RetainBox(ctx, a, old.ID); err != nil {
			return false, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("could not confirm stop of box %s on %s; no replacement started. Restore host access and retry", old.ID, a.Host)}
		}
	}
	var interrupted contract.Event
	if plan.Interrupted != "" {
		interrupted, err = s.event(old.Room, contract.Principal{Kind: contract.PrincipalSession, Session: old.Session}, contract.TurnEnded{Session: old.Session, Turn: plan.Interrupted, Outcome: contract.TurnStopped, Cause: contract.CauseInterrupted, Usage: contract.Usage{Model: plan.Model}})
		if err != nil {
			return false, failure(err)
		}
	}
	// This write also changes the retained sets of the source hosts. Recheck
	// the target after any wait for admission. This is a local proof check;
	// no host operation may run under the admission lock.
	unlock := s.store.LockAdmission()
	defer unlock()
	if problem := checkTarget(); problem != nil {
		return false, problem
	}
	err = s.withConversationProfile(plan.Profile, func(p conversationProfile) error {
		if p.Harness == contract.HarnessAgy || plan.Handoff != 0 && p.Harness != contract.HarnessPig {
			return store.ErrReplacementLegacy
		}
		var err error
		committed, err = s.store.ReplaceBox(ctx, plan, fresh, event, notice, interrupted)
		return err
	})
	return committed, replacementProblem(err)
}
