package engine

import (
	"context"
	"errors"
	"sync"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// A running direct call has no compute request to join at turn end. Keep only
// the wait signal here. The durable claim, not this map, prevents re-execution.
type runtimeTools struct {
	mu     sync.Mutex
	active map[contract.TurnID]*runningTools
}

type runningTools struct {
	count int
	done  chan struct{}
}

// RuntimeTool runs an engine operation on behalf of a provider turn. Register
// before the claim: everybody who can win against the seal is already visible
// to the waiter. No lock spans the store write or the operation itself.
func (s *Service) RuntimeTool(ctx context.Context, c private.Conversation, req contract.ToolRequest, invoke func() ([]byte, *contract.Error)) ([]byte, *contract.Error) {
	calls := &s.runtimeTools
	calls.mu.Lock()
	if calls.active == nil {
		calls.active = make(map[contract.TurnID]*runningTools)
	}
	pending := calls.active[req.Turn]
	if pending == nil {
		pending = &runningTools{done: make(chan struct{})}
		calls.active[req.Turn] = pending
	}
	pending.count++
	calls.mu.Unlock()
	defer func() {
		calls.mu.Lock()
		defer calls.mu.Unlock()
		pending.count--
		if pending.count == 0 {
			delete(calls.active, req.Turn)
			close(pending.done)
		}
	}()
	claimed, err := s.store.ClaimRuntimeTool(ctx, c, req.Turn, req.Call)
	if errors.Is(err, store.ErrToolNotGranted) {
		return nil, forbidden()
	}
	if err != nil {
		return nil, conversationProblem(err)
	}
	if !claimed {
		return nil, &contract.Error{Code: contract.ErrStale, Message: "this invocation was already claimed or its turn is settling; the outcome is unknown. Check history before repeating it"}
	}
	return invoke()
}

func (s *Service) sealRuntimeTools(ctx context.Context, session contract.SessionID, turn contract.TurnID) error {
	if err := s.store.SealRuntimeTools(ctx, session, turn); err != nil {
		return err
	}
	s.runtimeTools.mu.Lock()
	pending := s.runtimeTools.active[turn]
	s.runtimeTools.mu.Unlock()
	if pending == nil {
		return nil
	}
	select {
	case <-pending.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
