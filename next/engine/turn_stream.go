package engine

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// A runtimeTarget is the engine's binding for one conversation. An empty target
// denotes a session still served in its box. A failed lookup is never an empty target.
type runtimeTarget struct {
	generation string
	serve      func(context.Context, <-chan contract.BoxMessage) error
}

type runtimeLookup func(context.Context, contract.SessionID, contract.TurnID) (runtimeTarget, error)

// turnStream has one writer: the session dispatch loop. Only model traffic comes
// here. Everything else (including the tool pump) still goes straight to compute.
type turnStream struct {
	session    contract.SessionID
	lookup     runtimeLookup
	compute    chan<- contract.BoxMessage
	generation string
	in         chan contract.BoxMessage
	cancel     context.CancelFunc
	done       chan error
}

func (s *turnStream) close() {
	if s.cancel != nil {
		s.cancel()
		<-s.done
		s.generation, s.in, s.cancel, s.done = "", nil, nil, nil
	}
}

// bind runs for every start, including replay. Never reselect a running turn's
// provider on a steer or stop, even if the session now names another profile.
func (s *turnStream) bind(ctx context.Context, turn contract.TurnID) error {
	if s.lookup == nil {
		return nil
	}
	target, err := s.lookup(ctx, s.session, turn)
	if err != nil {
		return err
	}
	if target.generation == s.generation {
		return nil
	}
	s.close()
	if target.generation == "" {
		return nil
	}
	bound, cancel := context.WithCancel(ctx)
	in, done := make(chan contract.BoxMessage), make(chan error, 1)
	s.generation, s.in, s.cancel, s.done = target.generation, in, cancel, done
	go func() {
		err := target.serve(bound, in)
		if err == nil {
			err = errors.New("conversation stream closed")
		}
		done <- err
		close(done)
	}()
	return nil
}

func (s *turnStream) send(ctx context.Context, body contract.BoxMessageBody) error {
	out := s.compute
	if s.in != nil {
		out = s.in
	}
	select {
	case out <- contract.BoxMessage{Body: body}:
		return nil
	case err := <-s.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
