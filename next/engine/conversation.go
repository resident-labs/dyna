package engine

import (
	"context"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// Take the registry read lock before the writer, in the same order as profile
// assignments. Resolve on the name read inside Dispatch, not an earlier poll.
func (s *Service) dispatchConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay, stale bool) (contract.TurnID, []store.FeedInput, store.Conversation, error) {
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
	return s.store.DispatchConversation(ctx, session, turn, started, replay, stale, resolve)
}
