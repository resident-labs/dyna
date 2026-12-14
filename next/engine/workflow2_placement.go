package engine

import (
	"context"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// Resolve the owner and each role, including roles not yet used by a node,
// against one profile view and activation snapshot. The caller holds the
// registry read lock until the writer checks the placement and commits.
func (s *Service) workflow2Placement(ctx context.Context, owner store.Session, roles []contract.ProfileName, snapshot store.ProviderActivations, read func(context.Context) (accountCatalog, error), view profileView) (*store.Workflow2Placement, *contract.Error) {
	pin, err := s.store.SessionAccountPin(ctx, owner.ID)
	if err != nil {
		return nil, failure(err)
	}
	placement := &store.Workflow2Placement{Parent: owner.Profile, Revision: snapshot.Revision}
	for i, name := range append([]contract.ProfileName{owner.Profile}, roles...) {
		profile, err := view(name)
		if err != nil {
			return nil, invalid("unknown profile " + string(name))
		}
		profile.Agent = i != 0 // only the parent loads Pi packages
		admission, err := s.providerGate.admission(ctx, read, snapshot, owner.Room, owner.Root, pin, profile.admitTarget)
		if err != nil {
			return nil, failure(err)
		}
		if admission.Hold != "" {
			action := "wait for the provider switch to finish or choose another profile"
			switch admission.Hold {
			case contract.ProviderHoldAgyRetired:
				action = "Antigravity in boxes is retired; choose a PiG profile"
			case contract.ProviderHoldRoomDenied:
				action = "choose a profile whose account serves this room"
			case contract.ProviderHoldPinConflict:
				action = "check the session's account pin"
			case contract.ProviderHoldAmbiguous:
				action = "name the model's account provider in its profile"
			case contract.ProviderHoldInactive:
				action = "activate the provider runtime or choose an active profile"
			case contract.ProviderHoldPiPackages:
				action = "disable the session's Pi packages or choose a compatible owner profile"
			}
			return nil, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("profile %s is held (%s); %s", name, admission.Hold, action)}
		}
		if provider := acpProvider(profile.Harness); profile.Agent && provider != "" && admission.Activation.Provider != provider {
			return nil, invalid("profile " + string(name) + " needs an active isolated ACP runtime for workflow use; choose a PiG profile")
		}
		computeOnly := admission.Activation.Provider != ""
		if !profile.Agent {
			placement.ComputeOnly = computeOnly
		} else if placement.ComputeOnly != computeOnly {
			return nil, invalid(fmt.Sprintf("profile %s needs a different box layout from owner profile %s; choose profiles on the same side of the provider migration", name, owner.Profile))
		}
	}
	return placement, nil
}
