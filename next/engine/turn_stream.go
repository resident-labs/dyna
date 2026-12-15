package engine

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/providerhost"
)

type runtimeTarget struct {
	binding private.Conversation
	turn    contract.TurnID
	serve   func(context.Context, <-chan contract.BoxMessage, *runtimeAdmission) error
}

// A dispatch loop owns the compute channel, not the session's provider link.
// A reconnect takes a reference to the same link; an engine shutdown detaches
// the transport, not the provider's native worker.
type turnStream struct {
	handle  *live.Session
	channel *live.Channel
	compute chan<- contract.BoxMessage
	link    *live.RuntimeLink
}

func (s *turnStream) generation() string {
	if s.link == nil {
		return ""
	}
	select {
	case <-s.link.Done:
		return ""
	default:
		return s.link.Generation
	}
}

func (s *turnStream) done() <-chan struct{} {
	if s.link == nil {
		return nil
	}
	return s.link.Done
}

func (s *turnStream) bind(ctx context.Context, target runtimeTarget) error {
	if !s.handle.Lock() {
		return context.Canceled
	}
	defer s.handle.Unlock()
	if s.handle.Channel() != s.channel {
		return context.Canceled
	}
	if target.serve == nil {
		if s.handle.Runtime() != nil {
			return errors.New("cannot dispatch a bound runtime turn to compute")
		}
		s.link = nil
		return nil
	}
	if ctx == nil || target.binding.Generation == "" || target.binding.Workspace == "" {
		return errors.New("incomplete provider runtime binding")
	}
	// The wait belongs to the provider link, not to a particular compute
	// channel. A reconnect must not reset its pacing or launch a second worker.
	s.link = s.handle.AttachRuntime(ctx, target.binding.Activation.Generation, target.binding.Generation, target.binding.Workspace, target.turn, func(ctx context.Context, messages <-chan contract.BoxMessage, stop <-chan struct{}) error {
		admission := runtimeAdmission{stop: stop}
		defer admission.leave()
		for {
			err := target.serve(ctx, messages, &admission)
			if !errors.Is(err, providerhost.ErrCapacity) || !admission.wait(ctx) {
				return err
			}
		}
	})
	return nil
}

func (s *turnStream) send(ctx context.Context, body contract.BoxMessageBody) error {
	out := s.compute
	if s.link != nil {
		out = s.link.Messages
	}
	select {
	case out <- contract.BoxMessage{Body: body}:
		return nil
	case <-s.done():
		return s.link.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}
