package live

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// RuntimeLink outlives an individual compute channel. Only the session's current
// channel dispatches onto it. Done publishes Err to every waiter, including a
// replacement channel that attached while the old one was winding down.
type RuntimeLink struct {
	Generation, Workspace string
	OpeningTurn           contract.TurnID // immutable; only this turn is admitted by serve
	Messages              chan<- contract.BoxMessage
	Done                  <-chan struct{}
	Err                   error
	cancel                context.CancelFunc
	admissionStop         chan struct{}
	turn                  contract.TurnID
	idle                  *time.Timer
	activation            int64 // installation-wide generation, not an account ID
	keepUntil             time.Time
	toolMode              atomic.Value // contract.ToolMode
}

// SetToolMode records the actual tool surface mode reported by the live worker on /v1/box/channel.
func (l *RuntimeLink) SetToolMode(mode contract.ToolMode) {
	if l == nil {
		return
	}
	l.toolMode.Store(mode)
}

// ToolMode returns the live worker's reported tool mode, defaulting to legacy when unreported.
func (l *RuntimeLink) ToolMode() contract.ToolMode {
	if l == nil {
		return contract.ToolModeLegacy
	}
	if mode, ok := l.toolMode.Load().(contract.ToolMode); ok && mode == contract.ToolModeCore {
		return contract.ToolModeCore
	}
	return contract.ToolModeLegacy
}

func (s *Session) Runtime() *RuntimeLink { return s.runtime }

// SetAgentToolMode records the established tool mode for a persistent workflow agent on this session.
func (s *Session) SetAgentToolMode(agent string, mode contract.ToolMode) {
	if agent == "" {
		return
	}
	if s.agentModes == nil {
		s.agentModes = map[string]contract.ToolMode{}
	}
	s.agentModes[agent] = mode
}

// AgentToolMode returns the last reported tool mode for agent on this session, defaulting to legacy.
func (s *Session) AgentToolMode(agent string) contract.ToolMode {
	if mode, ok := s.agentModes[agent]; ok && mode == contract.ToolModeCore {
		return contract.ToolModeCore
	}
	return contract.ToolModeLegacy
}

// WakeAdmission interrupts a capacity wait, never an attached worker. The
// next claim checks the committed stop against the actual turn.
func (s *Session) WakeAdmission() {
	if link := s.runtime; link != nil {
		select {
		case link.admissionStop <- struct{}{}:
		default:
		}
	}
}

// AttachRuntime and DetachRuntime require the session lock. Neither waits on I/O.
func (s *Session) AttachRuntime(parent context.Context, activation int64, generation, workspace string, turn contract.TurnID, serve func(context.Context, <-chan contract.BoxMessage, <-chan struct{}) error) *RuntimeLink {
	if link := s.runtime; link != nil && link.activation == activation && link.Generation == generation && link.Workspace == workspace {
		select {
		case <-link.Done:
		default:
			if link.turn != turn {
				link.turn = turn
				if link.idle != nil {
					link.idle.Stop()
					link.idle = nil
				}
			}
			return link
		}
	}
	s.DetachRuntime()
	ctx, cancel := context.WithCancel(parent)
	messages, done := make(chan contract.BoxMessage), make(chan struct{})
	link := &RuntimeLink{activation: activation, Generation: generation, Workspace: workspace, OpeningTurn: turn, turn: turn, Messages: messages, Done: done, cancel: cancel, admissionStop: make(chan struct{}, 1)}
	s.runtime = link
	go func() {
		defer close(done)
		defer cancel()
		link.Err = serve(ctx, messages, link.admissionStop)
		if link.Err == nil {
			link.Err = errors.New("conversation stream closed")
		}
	}()
	return link
}

func (s *Session) DetachRuntime() {
	if s.runtime != nil {
		if s.runtime.idle != nil {
			s.runtime.idle.Stop()
		}
		s.runtime.cancel()
		s.runtime = nil
	}
}

// A short window after settlement keeps the outgoing model available to answer
// a profile change. Then release the transport even if a job keeps compute up.
// The provider decides whether the disconnected worker can safely park.
const handoffWindow = 2 * time.Minute

// RuntimeSettled requires the session lock. An old output replay can't set an
// idle deadline on a later turn, even on the same native conversation.
func (s *Session) RuntimeSettled(turn contract.TurnID) {
	link := s.runtime
	if link == nil || link.turn != turn || link.idle != nil {
		return
	}
	// Committing the turn can wake a profile change before settlement.
	// Don't shorten a handoff that dispatch has already requested.
	if grace := time.Now().Add(10 * time.Second); grace.After(link.keepUntil) {
		link.keepUntil = grace
	}
	link.idle = time.AfterFunc(handoffWindow, func() {
		if !s.Lock() {
			return
		}
		defer s.Unlock()
		if s.runtime == link && link.turn == turn {
			s.DetachRuntime()
		}
	})
}

// ProtectHandoff keeps capacity pressure from interrupting a requested summary.
// The ordinary idle deadline still applies to a quiet link.
func (s *Session) ProtectHandoff(link *RuntimeLink, until time.Time) {
	if !s.Lock() {
		return
	}
	defer s.Unlock()
	if link != nil && link == s.runtime && until.After(link.keepUntil) {
		link.keepUntil = until
	}
}

// YieldIdleRuntime starts the provider's normal disconnect grace early for one
// settled session. Don't wait on any session or touch another activation. A
// new turn clears idle under this same lock. Only the worker can confirm that
// all operations and transcript writes have finished and actually free a slot.
func (l *Live) YieldIdleRuntime(activation int64) bool {
	l.mu.Lock()
	sessions := slices.Collect(maps.Values(l.sessions))
	l.mu.Unlock()
	now := time.Now()
	for _, s := range sessions {
		if !s.mu.TryLock() {
			continue
		}
		link := s.runtime
		compacting := s.channel != nil && now.Before(s.channel.compactUntil)
		if !s.removed && !compacting && link != nil && link.activation == activation && link.idle != nil && !now.Before(link.keepUntil) {
			s.DetachRuntime()
			s.mu.Unlock()
			return true
		}
		s.mu.Unlock()
	}
	return false
}
