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
		var migrate bool
		err = s.withConversationProfile(current.Profile, func(p conversationProfile) error {
			admission, err := s.providerGate.admitModel(ctx, current, p.admitTarget)
			// A catalog refresh wakes pending work, not a turn whose inputs
			// were already taken. Reconnect that turn on its committed binding
			// now, but admit no new inputs until the catalog is ready.
			cold := errors.Is(err, errCatalogLoading)
			if cold && !replay {
				return nil
			}
			if err != nil && !cold {
				return err
			}
			// The process keeps its hello assignment across a channel reconnect.
			// Only a fresh hello can move a local PiG box to compute-only.
			if !stale && (admission.Activation.Account != "" || admission.Hold != "") {
				harness, err := s.store.BoxHarness(ctx, current.Box)
				if err != nil {
					return err
				}
				migrate = harness == contract.HarnessPig
			}
			plan := store.ConversationPlan{
				Admission: admission, ReplayOnly: cold || !contract.ComputeCoreReady(ctx), HandoffGeneration: live,
				Binding: store.ConversationBinding{Model: p.Model, Harness: p.Harness, Activation: admission.Activation, CompactTokens: p.CompactTokens, ToolPolicy: "dyna-v1"},
			}
			result, err = s.store.DispatchConversation(ctx, session, turn, started, replay, stale, plan)
			result.TextOnlyModels = p.TextOnlyModels
			return err
		})
		if err == nil && result.LostRuntime.Generation != 0 {
			// A restart during cooldown loses the in-memory retry, not the pending wake.
			s.providerGate.RecoverLostRuntime(result.LostRuntime)
		}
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
