package engine

import (
	"context"
	"database/sql"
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
	if errors.Is(err, sql.ErrNoRows) {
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
	detail := "The model conversation was lost. Check the transcript and outstanding jobs before repeating any operation."
	switch {
	case errors.Is(cause, store.ErrWorkspaceChanged):
		detail = "The workspace changed during this turn. Old local jobs may be lost. Check the checkout and host jobs before continuing."
	case errors.Is(cause, store.ErrConversationHeld), errors.Is(cause, providerhost.ErrRetirementUnconfirmed), errors.Is(cause, providerhost.ErrRuntimeLost):
		detail = "The provider is held or its runtime has changed. Check the account status and outstanding work before continuing."
	case errors.Is(cause, providerhost.ErrCapacity):
		detail = "The provider runtime has no free conversation slots. This turn did not start."
	}
	out := contract.TurnOutputRequest{Turn: c.Turn, Model: c.Model.ID, Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed, Error: detail}
	out.Usage.Model = out.Model
	if !errors.Is(cause, store.ErrWorkspaceChanged) {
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
	err = s.store.EndLostConversation(ctx, session.ID, out, event)
	if errors.Is(err, store.ErrTurnConflict) {
		return nil
	} // the worker's own output won the race
	if err == nil {
		s.reapWorkers()
	}
	return err
}
