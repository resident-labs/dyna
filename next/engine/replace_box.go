package engine

import (
	"context"
	"fmt"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type boxRetainer interface {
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
	plan, ok, err := s.store.PlanBoxReplacement(ctx, old, host)
	if err != nil || !ok {
		return false, replacementProblem(err)
	}
	// A stopped agy box may owe its next PiG launch a generation, not a
	// summary. Only the owner may choose a fresh workspace in its place.
	if plan.Handoff != 0 && event.From.Kind != contract.PrincipalOwner {
		return false, forbidden()
	}
	// An isolated ACP worker stays on the provider host. Only a legacy
	// box runs the harness locally and cannot leave its conversation behind.
	if !plan.ComputeOnly && s.ACPProfile(plan.Profile) {
		return false, replacementProblem(store.ErrReplacementLegacy)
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
	unlock := s.store.LockAdmission()
	defer unlock()
	err = s.withConversationProfile(plan.Profile, func(p conversationProfile) error {
		if !plan.ComputeOnly && p.Harness != contract.HarnessPig {
			return store.ErrReplacementLegacy
		}
		var err error
		committed, err = s.store.ReplaceBox(ctx, plan, fresh, event, notice, interrupted)
		return err
	})
	return committed, replacementProblem(err)
}
