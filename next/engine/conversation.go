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
		// A pre-upgrade channel must not replay even a previously admitted
		// turn, including after its session moved to PiG.
		if legacy, _, err := s.store.LegacyAgyLaunch(ctx, current.Box); err != nil || legacy {
			return store.SessionDispatch{}, err
		}
		var result store.SessionDispatch
		var migrate bool
		err = s.withConversationProfile(current.Profile, func(p conversationProfile) error {
			admission, err := s.providerGate.admitModel(ctx, current, p.admitTarget)
			// A successful catalog refresh wakes the waiting sessions.
			if errors.Is(err, errCatalogLoading) {
				return nil
			}
			if err != nil {
				return err
			}
			// The process keeps its hello assignment across a channel reconnect.
			// Only a fresh hello can move a local PiG box to compute-only.
			if !stale && p.Harness == contract.HarnessPig && admission.Activation.Account != "" {
				harness, err := s.store.BoxHarness(ctx, current.Box)
				if err != nil {
					return err
				}
				migrate = harness == contract.HarnessPig
			}
			plan := store.ConversationPlan{Admission: admission, HandoffGeneration: live, Binding: store.ConversationBinding{Model: p.Model, Harness: p.Harness, Activation: admission.Activation, CompactTokens: p.CompactTokens, ToolPolicy: "dyna-v1"}}
			result, err = s.store.DispatchConversation(ctx, session, turn, started, replay, stale, plan)
			result.TextOnlyModels = p.TextOnlyModels
			return err
		})
		if err == nil && migrate {
			// The reconciler retries StopStale even when the last terminal or
			// silent job ends without sending another input. Never wake a sleeper.
			if handle, ok := s.lookupSession(session); ok {
				if channel := handle.Channel(); channel != nil && ctx.Err() == nil {
					handle.MarkRefresh("governed-pig", false)
					channel.Wake()
				}
				handle.Unlock()
				s.reconciler.Kick()
			}
		}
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
