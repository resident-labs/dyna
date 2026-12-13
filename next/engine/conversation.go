package engine

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness"
)

// A provider switch can commit while admission is being read. The dispatch
// transaction detects that race before taking any deliveries.
func (s *Service) dispatchConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay, stale bool, live string) (store.SessionDispatch, error) {
	for {
		current, err := s.store.Session(ctx, session)
		if err != nil {
			return store.SessionDispatch{}, err
		}
		var result store.SessionDispatch
		err = s.withConversationProfile(current.Profile, func(p conversationProfile) error {
			plan := store.ConversationPlan{Profile: p.Profile, Live: live, Binding: store.ConversationBinding{Model: p.Model, Harness: p.Harness, CompactTokens: p.CompactTokens, ToolPolicy: "dyna-v1"}}
			if s.providerGate != nil {
				admission, err := s.providerGate.admitModel(ctx, current, p.admitTarget)
				if errors.Is(err, errCatalogLoading) {
					return nil // The catalog refresh wakes waiting sessions.
				}
				if err != nil {
					return err
				}
				plan.Admission = &admission
				plan.Binding.Activation = admission.Activation
			}
			var err error
			result, err = s.store.DispatchConversation(ctx, session, turn, started, replay, stale, plan)
			result.TextOnlyModels = p.TextOnlyModels
			return err
		})
		if !errors.Is(err, store.ErrAdmissionStale) {
			return result, err
		}
	}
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
