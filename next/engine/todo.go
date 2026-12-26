package engine

import (
	"context"
	"fmt"
	"slices"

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
	if i := slices.IndexFunc(req.Steps, func(step contract.TodoStep) bool {
		return step.State == contract.TodoWaiting && step.For == "@user"
	}); i >= 0 {
		questions, err := s.store.Questions(ctx, session.Room)
		if err != nil {
			return response, failure(err)
		}
		if !slices.ContainsFunc(questions, func(q contract.Question) bool {
			return q.Session == session.ID && q.State == contract.QuestionStatePending
		}) {
			return response, invalid(fmt.Sprintf("step %d waits for @user, but you have no open question to the user. If they have answered, update the step. If you haven't asked yet, ask with `dyna question ask` first. If a teammate asked them, wait for that teammate by name", i+1))
		}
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
