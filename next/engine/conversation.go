package engine

import (
	"context"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness"
)

// Take the registry read lock before the writer, in the same order as profile
// assignments. Resolve on the name read inside Dispatch, not an earlier poll.
func (s *Service) dispatchConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay, stale bool, live string) (store.SessionDispatch, error) {
	const policy = "dyna-v1"
	resolve := func(name contract.ProfileName) (store.ConversationBinding, error) {
		model, _, err := s.profiles.Model(name)
		return store.ConversationBinding{Model: model, Harness: s.profiles.Harness(name), CompactTokens: s.profiles.CompactionTokens(name), ToolPolicy: policy}, err
	}
	if p, ok := s.profiles.(*ProfileConfig); ok {
		p.mu.RLock()
		defer p.mu.RUnlock()
		resolve = func(name contract.ProfileName) (store.ConversationBinding, error) {
			v, ok := p.entries[name]
			if !ok {
				return store.ConversationBinding{}, fmt.Errorf("unknown profile %q", name)
			}
			return store.ConversationBinding{Model: v.modelChoice(), Harness: v.Harness, CompactTokens: v.CompactTokens, ToolPolicy: policy}, nil
		}
	}
	return s.store.DispatchConversation(ctx, session, turn, started, replay, stale, live, resolve)
}

// HandoffResult is private runtime context, never a post or a new input. Missing,
// oversized and unsuccessful answers all leave the recovery notice alone.
func (s *Service) HandoffResult(ctx context.Context, caller contract.Principal, req contract.HandoffResultRequest) (contract.HandoffResultResponse, *contract.Error) {
	var response contract.HandoffResultResponse
	if caller.Kind != contract.PrincipalSession {
		return response, forbidden()
	}
	if len(req.Summary) > 16<<10 {
		req.Summary = ""
	} else {
		req.Summary = harness.Mask(req.Summary)
	}
	if err := s.store.FinishHandoff(ctx, caller.Session, req, s.now()); err != nil {
		return response, failure(err)
	}
	return response, nil
}
