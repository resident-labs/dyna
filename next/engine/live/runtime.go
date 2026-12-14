package live

import (
	"context"
	"errors"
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
}

func (s *Session) Runtime() *RuntimeLink { return s.runtime }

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
func (s *Session) AttachRuntime(parent context.Context, generation, workspace string, turn contract.TurnID, serve func(context.Context, <-chan contract.BoxMessage, <-chan struct{}) error) *RuntimeLink {
	if link := s.runtime; link != nil && link.Generation == generation && link.Workspace == workspace {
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
	link := &RuntimeLink{Generation: generation, Workspace: workspace, OpeningTurn: turn, turn: turn, Messages: messages, Done: done, cancel: cancel, admissionStop: make(chan struct{}, 1)}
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
