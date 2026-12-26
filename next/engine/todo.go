package engine

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// TodoSet replaces the calling agent's own list.
func (s *Service) TodoSet(ctx context.Context, caller contract.Principal, req contract.TodoSetRequest) (contract.TodoSetResponse, *contract.Error) {
	var response contract.TodoSetResponse
	if caller.Kind != contract.PrincipalSession {
		return response, forbidden()
	}
	if problem := contract.CheckTodo(req.Steps); problem != "" {
		return response, invalid(problem)
	}
	session, problem := s.callerSession(ctx, caller)
	if problem != nil {
		return response, problem
	}
	event, err := s.event(session.Room, caller, contract.TodoChanged{Session: session.ID, Steps: req.Steps})
	if err != nil {
		return response, failure(err)
	}
	if err := s.store.SetTodo(ctx, event); err != nil {
		return response, failure(err)
	}
	return response, nil
}
