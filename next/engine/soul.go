package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/room"
)

// SessionSoul replaces a session's SOUL.md.
func (s *Service) SessionSoul(ctx context.Context, caller contract.Principal, req contract.SessionSoulRequest) (contract.SessionSoulResponse, *contract.Error) {
	var response contract.SessionSoulResponse
	req.Soul = strings.TrimSpace(req.Soul)
	if problem := contract.CheckSoul(req.Soul); problem != "" {
		return response, invalid(problem)
	}
	session, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	if problem := s.roomAccess(ctx, caller, session.Room); problem != nil {
		return response, problem
	}
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return response, failure(err)
	}
	if !maySetSoul(tree, caller, session.ID) {
		ask := "Ask the user to change it."
		if boss := tree.Boss(session.ID); boss != "" && boss != caller.Session {
			names, err := s.store.SessionNames(ctx, []contract.SessionID{boss})
			if err != nil {
				return response, failure(err)
			}
			ask = "Ask the user or " + names[boss] + " to change it."
		}
		whose := session.Name + "'s"
		if session.ID == caller.Session {
			whose = "your own"
		}
		return response, &contract.Error{Code: contract.ErrForbidden, Message: "you can't change " + whose + " SOUL.md. " + ask}
	}
	event, err := s.event(session.Room, caller, contract.SessionSoulChanged{Session: session.ID, Soul: req.Soul})
	if err != nil {
		return response, failure(err)
	}
	err = s.store.SetSoul(ctx, event)
	if errors.Is(err, store.ErrNotFound) {
		return response, &contract.Error{Code: contract.ErrNotFound, Message: "session " + session.Name + " is closed"}
	}
	if err != nil {
		return response, failure(err)
	}
	return response, nil
}

// maySetSoul is the whole rule for who may change a SOUL.md: the user, whoever the agent reports to, and for a council member
// another member. Nobody changes their own.
func maySetSoul(tree room.Tree, caller contract.Principal, target contract.SessionID) bool {
	return caller.Kind == contract.PrincipalOwner ||
		caller.Session != target && (tree.CanManage(caller, target) || tree.IsMember(caller.Session) && tree.IsMember(target))
}
