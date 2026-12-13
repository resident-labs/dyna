package live

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// RuntimeLink outlives an individual compute channel. Only the session's current
// channel dispatches onto it. Done publishes Err to every waiter, including a
// replacement channel that attached while the old one was winding down.
type RuntimeLink struct {
	Generation, Workspace string
	Messages              chan<- contract.BoxMessage
	Done                  <-chan struct{}
	Err                   error
	cancel                context.CancelFunc
}

func (s *Session) Runtime() *RuntimeLink { return s.runtime }

// AttachRuntime and DetachRuntime require the session lock. Neither waits on I/O.
func (s *Session) AttachRuntime(parent context.Context, generation, workspace string, serve func(context.Context, <-chan contract.BoxMessage) error) *RuntimeLink {
	if link := s.runtime; link != nil && link.Generation == generation && link.Workspace == workspace {
		select {
		case <-link.Done:
		default:
			return link
		}
	}
	s.DetachRuntime()
	ctx, cancel := context.WithCancel(parent)
	messages, done := make(chan contract.BoxMessage), make(chan struct{})
	link := &RuntimeLink{Generation: generation, Workspace: workspace, Messages: messages, Done: done, cancel: cancel}
	s.runtime = link
	go func() {
		defer close(done)
		defer cancel()
		link.Err = serve(ctx, messages)
		if link.Err == nil {
			link.Err = errors.New("conversation stream closed")
		}
	}()
	return link
}

func (s *Session) DetachRuntime() {
	if s.runtime != nil {
		s.runtime.cancel()
		s.runtime = nil
	}
}
