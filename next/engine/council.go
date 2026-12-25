package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func councilProblem(err error) *contract.Error {
	var tree *store.TreeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &tree):
		return invalid(tree.Error())
	case errors.Is(err, store.ErrTreeForbidden):
		return &contract.Error{Code: contract.ErrForbidden, Message: "only the owner and the room's members do that; ask your parent"}
	case errors.Is(err, store.ErrVoteAnswered):
		return &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
	case errors.Is(err, sql.ErrNoRows):
		return &contract.Error{Code: contract.ErrNotFound, Message: "no such vote asked you anything"}
	}
	return failure(err)
}

// CouncilAdd adds a member: a new session, or one of the crew that keeps its conversation.
func (s *Service) CouncilAdd(ctx context.Context, caller contract.Principal, req contract.CouncilAddRequest) (contract.CouncilAddResponse, *contract.Error) {
	var response contract.CouncilAddResponse
	if problem := contract.CheckPerspective(req.Perspective); problem != "" {
		return response, invalid(problem)
	}
	if problem := s.requireRoot(ctx, caller, req.Room); problem != nil {
		return response, problem
	}
	if req.Session == "" {
		members, err := s.store.Members(ctx, req.Room)
		if err != nil {
			return response, failure(err)
		}
		if len(members) == 0 {
			return response, &contract.Error{Code: contract.ErrNotFound, Message: "room not found"}
		}
		if req.Profile == "" {
			req.Profile = members[0].Profile
		}
		started, problem := s.startSession(ctx, caller, contract.SessionStartRequest{Room: req.Room, Profile: req.Profile, Member: true, Perspective: req.Perspective}, "", 0, 0)
		return contract.CouncilAddResponse{Session: started.Session, Name: started.Name}, problem
	}
	session, problem := s.roomSession(ctx, req.Room, req.Session)
	if problem != nil {
		return response, problem
	}
	if problem := s.changeCouncil(ctx, caller, session, contract.CouncilChanged{Session: session.ID, Member: true, Perspective: req.Perspective}, s.store.Promote); problem != nil {
		return response, problem
	}
	s.refreshBox(ctx, session)
	return contract.CouncilAddResponse{Session: session.ID, Name: session.Name}, nil
}

// CouncilSet changes where a member looks first.
func (s *Service) CouncilSet(ctx context.Context, caller contract.Principal, req contract.CouncilSetRequest) (contract.CouncilSetResponse, *contract.Error) {
	var response contract.CouncilSetResponse
	if problem := contract.CheckPerspective(req.Perspective); problem != "" {
		return response, invalid(problem)
	}
	session, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	return response, s.changeCouncil(ctx, caller, session, contract.CouncilChanged{Session: session.ID, Member: true, Perspective: req.Perspective}, s.store.SetPerspective)
}

// CouncilRemove moves a member into the crew under another one, who takes over its jobs.
func (s *Service) CouncilRemove(ctx context.Context, caller contract.Principal, req contract.CouncilRemoveRequest) (contract.CouncilRemoveResponse, *contract.Error) {
	var response contract.CouncilRemoveResponse
	session, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	var to contract.SessionID
	if problem := s.changeCouncil(ctx, caller, session, contract.CouncilChanged{Session: session.ID}, func(ctx context.Context, event contract.Event) (err error) {
		to, err = s.store.Demote(ctx, event)
		return err
	}); problem != nil {
		return response, problem
	}
	s.refreshBox(ctx, session)
	names, err := s.store.SessionNames(ctx, []contract.SessionID{to})
	if err != nil {
		return response, failure(err)
	}
	response.To = names[to]
	return response, nil
}

func (s *Service) changeCouncil(ctx context.Context, caller contract.Principal, session store.Session, body contract.CouncilChanged, change func(context.Context, contract.Event) error) *contract.Error {
	if problem := s.requireRoot(ctx, caller, session.Room); problem != nil {
		return problem
	}
	event, err := s.event(session.Room, caller, body)
	if err != nil {
		return failure(err)
	}
	return councilProblem(change(ctx, event))
}

// roomSession finds an open session of a room by name or ID.
func (s *Service) roomSession(ctx context.Context, room contract.RoomID, ref contract.SessionID) (store.Session, *contract.Error) {
	session, err := s.store.SessionByName(ctx, room, string(ref))
	if errors.Is(err, store.ErrNotFound) {
		session, err = s.store.Session(ctx, ref)
	}
	if errors.Is(err, store.ErrNotFound) || err == nil && session.Room != room {
		return session, &contract.Error{Code: contract.ErrNotFound, Message: "no open session named " + string(ref) + " in this room"}
	}
	if err != nil {
		return session, failure(err)
	}
	return session, nil
}

// CouncilAsk opens a vote among the room's members.
func (s *Service) CouncilAsk(ctx context.Context, caller contract.Principal, req contract.CouncilAskRequest) (contract.CouncilAskResponse, *contract.Error) {
	var response contract.CouncilAskResponse
	if strings.TrimSpace(req.Question) == "" {
		return response, invalid("a question is required")
	}
	if problem := s.requireRoot(ctx, caller, req.Room); problem != nil {
		return response, problem
	}
	now := s.now()
	vote, err := id("vote_", now)
	if err != nil {
		return response, failure(err)
	}
	event, err := s.event(req.Room, caller, contract.VoteAsked{Vote: contract.VoteID(vote), Question: req.Question, Closes: now.Add(store.VoteOpen).UTC()})
	if err != nil {
		return response, failure(err)
	}
	if err := s.store.AskCouncil(ctx, event); err != nil {
		return response, councilProblem(err)
	}
	return contract.CouncilAskResponse{Vote: contract.VoteID(vote)}, nil
}

// CouncilAnswer takes one member's answer, sealed until the vote closes.
func (s *Service) CouncilAnswer(ctx context.Context, caller contract.Principal, req contract.CouncilAnswerRequest) (contract.CouncilAnswerResponse, *contract.Error) {
	var response contract.CouncilAnswerResponse
	if !req.Answer.Valid() {
		return response, invalid("answer yes, fix or no")
	}
	if strings.TrimSpace(req.Reason) == "" {
		return response, invalid("give your reasons; fix and no name what breaks")
	}
	self, problem := s.callerSession(ctx, caller)
	if problem != nil {
		return response, problem
	}
	return response, councilProblem(s.store.AnswerVote(ctx, self.Room, self.ID, req, s.now()))
}
