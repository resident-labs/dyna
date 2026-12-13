package engine

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// A transport break is not a turn failure. Replay the committed turn once on
// the same worker. Never reconstruct it from an in-memory list of messages:
// steering and stop may already have committed, and a private ask is one-shot.
func (s *Service) recoverLink(ctx context.Context, session store.Session, link *live.RuntimeLink, retried contract.TurnID) (contract.TurnID, error) {
	c, err := s.store.SessionConversation(ctx, session.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if c.Generation != link.Generation || c.Workspace != link.Workspace {
		return "", nil
	}
	current, err := s.store.Session(ctx, session.ID)
	if err != nil {
		return "", err
	}
	if current.Turn == "" || current.Turn != c.Turn {
		return "", nil
	}
	if errors.Is(link.Err, providerhost.ErrDisconnected) && retried != c.Turn {
		return c.Turn, nil
	}
	return "", s.failRuntimeTurn(ctx, current, c, link.Err)
}

// Ending the turn and surrendering its native generation are a single commit.
// Never send an old workspace's operations to a replacement to discover what
// happened. A fresh box already reported the old local jobs lost at hello.
func (s *Service) failRuntimeTurn(ctx context.Context, session store.Session, c store.Conversation, cause error) error {
	failureCause := contract.CauseInterrupted
	detail := "The model conversation was lost. Check the transcript and outstanding jobs before repeating any operation."
	switch {
	case errors.Is(cause, store.ErrWorkspaceChanged):
		detail = "The workspace changed during this turn. Old local jobs may be lost. Check the checkout and host jobs before continuing."
	case errors.Is(cause, store.ErrConversationHeld), errors.Is(cause, providerhost.ErrRetirementUnconfirmed), errors.Is(cause, providerhost.ErrRuntimeLost):
		detail = "The provider is held or its runtime has changed. Check the account status and outstanding work before continuing."
	case errors.Is(cause, providerhost.ErrCapacity):
		failureCause = contract.CauseSetupFailed
		detail = "The provider runtime has no free conversation slots. This turn did not start."
	}
	out := contract.TurnOutputRequest{Turn: c.Turn, Model: c.Model.ID, Outcome: contract.TurnFailed, Cause: failureCause, Error: detail}
	out.Usage.Model = out.Model
	if !errors.Is(cause, store.ErrWorkspaceChanged) {
		// The compute pump is independent of dispatch. Leave the channel open
		// while the last outstanding operations settle, rather than dropping it
		// every time a short HTTP reporting deadline elapses.
		jobs, hosts, err := s.computeJobs(ctx, session.ID, c.Workspace, c.Turn)
		if err != nil {
			return err
		}
		out.Jobs, out.HostJobs, out.ShellJobs = jobs, hosts, len(jobs)
	}
	event, err := s.event(session.Room, contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}, contract.TurnEnded{Session: session.ID, Turn: c.Turn, Outcome: out.Outcome, Cause: out.Cause, Error: detail, Usage: out.Usage, Jobs: out.Jobs, HostJobs: out.HostJobs, ShellJobs: out.ShellJobs})
	if err != nil {
		return err
	}
	if out.Cause == contract.CauseSetupFailed {
		// A full runtime refused admission before opening a worker. Keep both
		// the task and any previously parked conversation for the next wake.
		err = s.store.EndTurn(ctx, session.ID, out, event)
	} else {
		err = s.store.EndLostConversation(ctx, session.ID, out, event)
	}
	// The worker's own output can win the race.
	if errors.Is(err, store.ErrTurnConflict) {
		return nil
	}
	if err == nil {
		s.reapWorkers()
	}
	return err
}
