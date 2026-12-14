package engine

import (
	"context"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// A failed lookup or a broken stream is not evidence that a worker is gone.
// Pace consecutive failures, not the lifetime number of reconnects in a turn.
type runtimeLinkRetry struct {
	last  time.Time
	delay time.Duration
}

func (r *runtimeLinkRetry) wait(ctx context.Context, err error) bool {
	switch {
	case err == nil, ctx.Err() != nil, errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrWorkspaceChanged), errors.Is(err, store.ErrConversationHeld), errors.Is(err, store.ErrAdmissionStopped),
		errors.Is(err, providerhost.ErrConversationLost), errors.Is(err, providerhost.ErrRuntimeLost), errors.Is(err, providerhost.ErrRetirementUnconfirmed), errors.Is(err, providerhost.ErrCapacity):
		return false
	}
	if time.Since(r.last) > time.Minute {
		r.delay = 250 * time.Millisecond
	} else {
		r.delay = min(2*r.delay, 30*time.Second)
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(r.delay):
		r.last = time.Now()
		return true
	}
}

// Reconstruct the committed inputs and stop from the store, never from a list
// of sent messages. ClaimWorker only permits strict resume after first use.
func (s *Service) recoverLink(ctx context.Context, session store.Session, link *live.RuntimeLink, retry *runtimeLinkRetry) error {
	c, err := s.store.SessionConversation(ctx, session.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Generation != link.Generation || c.Workspace != link.Workspace || c.Turn == "" {
		return nil
	}
	current, err := s.store.Session(ctx, session.ID)
	if err != nil {
		return err
	}
	if current.Turn != c.Turn || errors.Is(link.Err, store.ErrNotFound) {
		return nil
	}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.runtime.ctx, cancel)()
	if retry.wait(attempt, link.Err) {
		return nil
	}
	if err := attempt.Err(); err != nil {
		return err
	}
	return s.failRuntimeTurn(attempt, current, c, link.Err)
}

// Ending the turn and surrendering its native generation are a single commit.
// Never send an old workspace's operations to a replacement to discover what
// happened. A fresh box already reported the old local jobs lost at hello.
func (s *Service) failRuntimeTurn(ctx context.Context, session store.Session, c store.Conversation, cause error) error {
	outcome, failureCause := contract.TurnFailed, contract.CauseInterrupted
	detail := "The model conversation was lost. Check the transcript and outstanding jobs before repeating any operation."
	var lostGeneration int64
	switch {
	case errors.Is(cause, providerhost.ErrRuntimeLost):
		lostGeneration = c.Activation.Generation
	case errors.Is(cause, store.ErrWorkspaceChanged):
		detail = "The workspace changed during this turn. Old local jobs may be lost. Check the checkout and host jobs before continuing."
	case errors.Is(cause, store.ErrConversationHeld):
		// Another session may already have discovered the loss and begun
		// or completed recovery before this channel reconnected.
		state, err := s.store.ProviderActivations(ctx)
		if err != nil {
			return err
		}
		row := state.Providers[c.Activation.Provider]
		if row.Account == c.Activation.Account && (row.Serving() && row.Generation > c.Activation.Generation || row.State == contract.ProviderSwitching && row.Attempt.Account == row.Account) {
			lostGeneration = c.Activation.Generation
		} else {
			detail = "The provider is no longer serving this conversation. Check the transcript and outstanding jobs before continuing."
		}
	case errors.Is(cause, store.ErrAdmissionStopped):
		outcome, failureCause, detail = contract.TurnStopped, contract.CauseNotStarted, ""
	}
	out := contract.TurnOutputRequest{Turn: c.Turn, Model: c.Model.ID, Outcome: outcome, Cause: failureCause, Error: detail}
	out.Usage.Model = out.Model
	if err := s.sealRuntimeTools(ctx, session.ID, c.Turn); err != nil {
		return err
	}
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
	if out.Cause == contract.CauseNotStarted {
		// Preserve the unstarted inputs and the parked worker's strict claim.
		err = s.store.EndTurn(ctx, session.ID, out, event)
		if err == nil {
			// A stop can win just before reuse of an idle link. Release it on
			// the same handoff timer as an ordinary worker result.
			if handle, ok := s.lookupSession(session.ID); ok {
				handle.RuntimeSettled(c.Turn)
				handle.Unlock()
			}
		}
	} else {
		err = s.store.EndLostConversation(ctx, session.ID, out, event, lostGeneration)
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
