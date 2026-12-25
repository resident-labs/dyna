package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// RoomDelete records the intent; the reconciler does the rest and resumes it after a restart (5.9).
func (s *Service) RoomDelete(ctx context.Context, caller contract.Principal, req contract.RoomDeleteRequest) (contract.RoomDeleteResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.RoomDeleteResponse{}, forbidden()
	}
	if !req.Discard {
		return contract.RoomDeleteResponse{}, invalid("deleting a room discards all its work, so it needs discard")
	}
	event, err := s.event(req.Room, caller, contract.RoomDeleting{})
	if err != nil {
		return contract.RoomDeleteResponse{}, failure(err)
	}
	var limited *store.RoomLimitedError
	err = s.store.MarkRoomDeleting(ctx, req.Room, event)
	if errors.As(err, &limited) {
		return contract.RoomDeleteResponse{}, &contract.Error{Code: contract.ErrRoomLimited, Message: limited.Error(), Limited: &limited.Limited}
	}
	if err != nil {
		return contract.RoomDeleteResponse{}, failure(err)
	}
	_ = s.StopHostexecs(ctx) // The intent is durable, and the engine's sweep retries a stop that fails here.
	s.reconciler.Kick()
	return contract.RoomDeleteResponse{}, nil
}

// HostSetLimits replaces a host's room limit, which is how the owner clears a room_limited refusal for a host.
func (s *Service) HostSetLimits(ctx context.Context, caller contract.Principal, req contract.HostSetLimitsRequest) (contract.HostSetLimitsResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.HostSetLimitsResponse{}, forbidden()
	}
	if err := s.store.SetHostRooms(ctx, req.Host, req.Rooms); err != nil {
		return contract.HostSetLimitsResponse{}, failure(err)
	}
	s.reconciler.Kick()
	return contract.HostSetLimitsResponse{}, nil
}

// HostSet turns a host's agents and CI switches. Admission and the CI pool read them on their next pass.
func (s *Service) HostSet(ctx context.Context, caller contract.Principal, req contract.HostSetRequest) (contract.HostSetResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.HostSetResponse{}, forbidden()
	}
	if req.Agents == nil && req.CI == nil && req.CIScale == nil && !req.ClearCreateProblem {
		return contract.HostSetResponse{}, invalid("set agents, ci, ciScale or clear the create problem")
	}
	if req.CIScale != nil && (*req.CIScale < 1 || *req.CIScale > 4) {
		return contract.HostSetResponse{}, invalid("ciScale must be between 1 and 4")
	}
	execOnly, err := s.store.ExecOnly(ctx, req.Host)
	if err != nil {
		return contract.HostSetResponse{}, failure(err)
	}
	if execOnly && (req.Agents != nil && *req.Agents || req.CI != nil && *req.CI) {
		return contract.HostSetResponse{}, invalid("exec-only hosts cannot enable agents or CI without full verification; choose a verified compute host")
	}
	if err := s.store.SetHostSwitches(ctx, req.Host, req.Agents, req.CI, req.CIScale, req.ClearCreateProblem, func(room contract.RoomID, body contract.EventBody) (contract.Event, error) {
		return s.event(room, caller, body)
	}); err != nil {
		return contract.HostSetResponse{}, failure(err)
	}
	s.reconciler.Kick()
	return contract.HostSetResponse{}, nil
}

// RoomSet changes a room's settings. Only the owner does, and an unset one stays.
func (s *Service) RoomSet(ctx context.Context, caller contract.Principal, req contract.RoomSetRequest) (contract.RoomSetResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		if req.GitHubWrites != nil {
			return contract.RoomSetResponse{}, githubWritesRefusal(contract.ErrForbidden, contract.GitHubWriteOwnerOnly, "only the owner changes a room's githubWrites setting")
		}
		return contract.RoomSetResponse{}, forbidden()
	}
	if len(req.RootApproves) == 0 && req.GitHubWrites == nil && req.GitSigning == nil && req.Browser == nil && req.Wants == nil {
		return contract.RoomSetResponse{}, invalid("set rootApproves, githubWrites, gitSigning, browser or wants")
	}
	room, _, err := s.store.ResolveRoom(ctx, string(req.Room)) // the CLI passes a name or an ID
	if err != nil {
		return contract.RoomSetResponse{}, invalid("unknown room")
	}
	req.Room = room
	for kind := range req.RootApproves {
		if !slices.Contains(contract.AllRootApprovals, kind) {
			return contract.RoomSetResponse{}, invalid(fmt.Sprintf("rootApproves has no kind %q; the kinds are %v", kind, contract.AllRootApprovals))
		}
	}
	var wants string
	if req.Wants != nil {
		// One line, since it is one entry in every other root's contacts.
		if wants = strings.Join(strings.Fields(*req.Wants), " "); utf8.RuneCountInString(wants) > 200 {
			return contract.RoomSetResponse{}, invalid("wants is at most 200 characters")
		}
	}
	var writes contract.GitHubWrites
	if req.GitHubWrites != nil {
		var refusal *contract.Error
		if writes, refusal = s.checkedGitHubWrites(ctx, req.Room, *req.GitHubWrites); refusal != nil {
			return contract.RoomSetResponse{}, refusal
		}
	}
	if len(req.RootApproves) > 0 {
		if err := s.store.SetRoomRootApproves(ctx, req.Room, req.RootApproves); err != nil {
			return contract.RoomSetResponse{}, failure(err)
		}
	}
	if req.GitHubWrites != nil {
		if err := s.store.SetRoomGitHubWrites(ctx, req.Room, writes); err != nil {
			return contract.RoomSetResponse{}, failure(err)
		}
	}
	if req.GitSigning != nil {
		if err := s.store.SetRoomGitSigning(ctx, req.Room, *req.GitSigning); err != nil {
			return contract.RoomSetResponse{}, failure(err)
		}
	}
	if req.Browser != nil {
		name := *req.Browser
		if name != "" && !box.ValidBrowserName(name) {
			return contract.RoomSetResponse{}, browserNameError(name)
		}
		if err := s.store.SetRoomBrowser(ctx, req.Room, name); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return contract.RoomSetResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("unknown browser profile %q", name)}
			}
			return contract.RoomSetResponse{}, failure(err)
		}
	}
	if req.Wants != nil {
		if err := s.store.SetRoomWants(ctx, req.Room, wants); err != nil {
			return contract.RoomSetResponse{}, failure(err)
		}
	}
	return contract.RoomSetResponse{}, nil
}

// roomWrite runs a write to the room's folder while no deletion can remove it, and refuses a room that is going or gone.
// So nothing recreates a folder after the deletion removed it.
func (s *Service) roomWrite(ctx context.Context, room contract.RoomID, write func() error) error {
	s.roomData.RLock()
	defer s.roomData.RUnlock()
	if err := s.store.RoomOpen(ctx, room); err != nil {
		return err
	}
	return write()
}

// RemoveRoomData removes the room's folder on the control plane, after waiting for writes that passed roomWrite.
func (s *Service) RemoveRoomData(room contract.RoomID) error {
	dir, err := s.layout.Room(room)
	if err != nil {
		return err
	}
	s.roomData.Lock()
	defer s.roomData.Unlock()
	err = os.RemoveAll(dir)
	if err == nil {
		return nil
	}
	// A box can leave read-only folders and files under a subordinate ID in its shared folder. Only the user namespace can remove those.
	if out, unshareErr := exec.Command("podman", "unshare", "rm", "-rf", "--", dir).CombinedOutput(); unshareErr != nil {
		return fmt.Errorf("%w: %v: %s", err, unshareErr, out)
	}
	return nil
}

// RoomDeleted tells the owner's stream that the room is gone. No row can hold this event, so it goes out live.
func (s *Service) RoomDeleted(room contract.RoomID) {
	event, err := s.engineEvent(room, contract.RoomDeleted{})
	if err == nil {
		s.live.Publish(room, event, true)
	}
}
