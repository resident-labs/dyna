package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func (s *Service) RoomList(ctx context.Context, caller contract.Principal, _ contract.RoomListRequest) (contract.RoomListResponse, *contract.Error) {
	result, items, err := s.store.RoomList(ctx)
	if err != nil {
		return contract.RoomListResponse{}, failure(err)
	}
	newest := make([]uint64, len(result.Rooms))
	for _, item := range items {
		for i := range result.Rooms {
			if result.Rooms[i].ID != item.Room {
				continue
			}
			if item.Operation != "" {
				if s.approvals != nil {
					decider, err := s.approvals.DeciderForID(ctx, item.Operation)
					if err != nil {
						return contract.RoomListResponse{}, failure(err)
					}
					if decider != "" {
						continue
					}
				}
				result.Rooms[i].Waiting = append(result.Rooms[i].Waiting, item.Operation)
				continue
			}
			if item.Question != "" {
				result.Rooms[i].Questions = append(result.Rooms[i].Questions, item.Question)
				continue
			}
			result.Rooms[i].Working = append(result.Rooms[i].Working, item.Session)
			activity, order, _ := s.live.Activity(item.Session)
			if activity.Turn == item.Turn && activity.Label != "" && order > newest[i] {
				newest[i] = order
				result.Rooms[i].Latest = &contract.RoomActivity{Session: activity.Session, Name: item.Name, Label: activity.Label}
			}
		}
	}
	return result, nil
}

func (s *Service) SessionList(ctx context.Context, caller contract.Principal, req contract.SessionListRequest) (contract.SessionListResponse, *contract.Error) {
	if e := s.roomAccess(ctx, caller, req.Room); e != nil {
		return contract.SessionListResponse{}, e
	}
	// A session reads the list as tool output, which its harness cuts at about 10 KB, so it gets a page unless it asks for a size.
	if req.Parent != "" && !sessionID.MatchString(string(req.Parent)) {
		parent, err := s.store.SessionByName(ctx, req.Room, string(req.Parent))
		if errors.Is(err, store.ErrNotFound) {
			return contract.SessionListResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no open session named %q in this room", req.Parent)}
		}
		if err != nil {
			return contract.SessionListResponse{}, failure(err)
		}
		req.Parent = parent.ID
	}
	limit := req.Limit
	if limit == 0 && caller.Kind == contract.PrincipalSession {
		limit = contract.SessionListPage
	}
	result, err := s.store.SessionList(ctx, req, limit)
	if err != nil {
		return contract.SessionListResponse{}, failure(err)
	}
	if err := s.providerWaits(ctx, req.Room, result.Sessions); err != nil {
		return contract.SessionListResponse{}, failure(err)
	}
	for i := range result.Sessions {
		session := &result.Sessions[i]
		if session.Start == nil && s.startStatus != nil && (session.BoxState == contract.BoxCreating || session.BoxState == contract.BoxStarting) {
			session.Start = s.startStatus(session.Box)
		}
		activity, _, activityAt := s.live.Activity(session.ID)
		session.Computer = contract.ComputerStopped
		if handle, ok := s.live.LookupSession(session.ID); ok && handle.Lock() {
			session.Computer = handle.ComputerState()
			handle.Unlock()
		}
		if session.Turn != "" && activity.Turn == session.Turn {
			session.Activity = activity.Label
			session.ActivityKind = activity.Kind
			session.ActivityAt = activityAt
		}
	}
	return result, nil
}

// providerWaits explains queued work without refreshing the proxy, scheduling
// a dispatch or recording a notice. Read the room's pins and catalog once.
func (s *Service) providerWaits(ctx context.Context, room contract.RoomID, sessions []contract.SessionSummary) error {
	snapshot, err := s.store.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	waits, err := s.store.ProviderWaits(ctx, room)
	if err != nil || len(waits) == 0 {
		return err
	}
	bindings, err := s.store.Accounts(ctx)
	if err != nil {
		return err
	}
	a := s.providerGate
	a.modelsMu.Lock()
	cold := a.models == nil
	a.modelsMu.Unlock()
	catalog := a.serving(bindings)
	read := func(context.Context) (accountCatalog, error) {
		if cold {
			return accountCatalog{}, errCatalogLoading
		}
		return catalog, nil
	}
	limits, err := s.store.ACPLimits(ctx, s.now())
	if err != nil {
		return err
	}
	view, _, release := s.readProfiles()
	defer release()
	for i := range sessions {
		session := &sessions[i]
		wait, ok := waits[session.ID]
		if !ok || session.Turn != "" || session.BoxState == contract.BoxFailed || session.BoxState == contract.BoxLost || session.Waiting != nil && session.Waiting.Kind == contract.WaitOwner {
			continue
		}
		profile, err := view(session.Profile)
		if err != nil {
			continue
		}
		admission, err := a.admission(ctx, read, snapshot, room, session.Parent == "", wait.Pin, profile.admitTarget)
		var reason string
		switch {
		case errors.Is(err, errCatalogLoading):
			reason = "account list"
		case err != nil:
			reason = "provider unavailable"
		case admission.Hold == contract.ProviderHoldAgyRetired:
			reason = "Antigravity in boxes is retired; choose a PiG profile"
		case admission.Hold == contract.ProviderHoldSwitching && profile.Harness == contract.HarnessVibe:
			reason = "isolated Vibe runtime"
		case admission.Hold == contract.ProviderHoldSwitching:
			reason = "account switch"
		case admission.Hold == contract.ProviderHoldRoomDenied:
			reason = "room not allowed"
		case admission.Hold == contract.ProviderHoldPinConflict:
			reason = "account pin conflict"
		case admission.Hold == contract.ProviderHoldAmbiguous:
			reason = "choose provider"
		case admission.Hold == contract.ProviderHoldInactive:
			reason = "activate isolated provider runtime"
		case admission.Hold == contract.ProviderHoldPiPackages:
			reason = "Pi packages"
		case admission.Activation.Provider == contract.ProviderAgy && !limits[admission.Activation.Account].Until.IsZero():
			reason = "Antigravity quota"
		case admission.Activation.Provider == contract.ProviderVibe && !limits[admission.Activation.Account].Until.IsZero():
			reason = "Vibe quota"
		case session.BoxState == contract.BoxReady && wait.ComputeOnly != (admission.Activation.Account != ""):
			reason = "box migration"
		default:
			continue
		}
		session.Waiting = &contract.SessionWaiting{Kind: contract.WaitProvider, Count: 1, Name: reason}
	}
	return nil
}
