package engine

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness"
)

// sendAgent queues a message for the session's box. It reports false when the box has no channel or it does not take it.
func (s *Service) sendAgent(session contract.SessionID, body contract.BoxMessageBody) bool {
	handle, ok := s.live.LookupSession(session)
	if !ok || !handle.Lock() {
		return false
	}
	defer handle.Unlock()
	channel := handle.Channel()
	return channel != nil && channel.SendAgent(body)
}

// agentOf finds the agent turn a box calls about, which must be its own.
func (s *Service) agentOf(ctx context.Context, caller contract.Principal, id contract.AgentID) (store.Agent, store.Session, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return store.Agent{}, store.Session{}, forbidden()
	}
	agent, err := s.store.Agent(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (agent.Session != caller.Session || agent.Run == "") {
		return agent, store.Session{}, &contract.Error{Code: contract.ErrNotFound, Message: "agent not found"}
	}
	if err != nil {
		return agent, store.Session{}, failure(err)
	}
	session, problem := s.callerSession(ctx, caller)
	return agent, session, problem
}

// AgentDispatch binds a turn only after the box has reserved its name and slots.
// Resolve the current profile here: the one a long-lived script got on startup
// can be stale by the time a queued node actually starts.
func (s *Service) AgentDispatch(ctx context.Context, caller contract.Principal, req contract.AgentDispatchRequest) (contract.AgentDispatchResponse, *contract.Error) {
	var response contract.AgentDispatchResponse
	_, session, problem := s.agentOf(ctx, caller, req.Turn.ID)
	if problem != nil {
		return response, problem
	}
	name := req.Turn.Profile.Name
	if problem := s.pigOnly(name, "agents"); problem != nil {
		return response, problem
	}
	profile, err := s.workflowProfile(name)
	if err != nil {
		return response, invalid("unknown profile " + string(name))
	}
	generation, err := id("agent_", s.now())
	if err != nil {
		return response, failure(err)
	}
	binding := store.ConversationBinding{Model: profile.Model, Harness: contract.HarnessPig, CompactTokens: profile.CompactTokens}
	c, err := s.store.DispatchAgent(ctx, session.ID, req, generation, binding)
	if err != nil {
		return response, failure(err)
	}
	return contract.AgentDispatchResponse{Conversation: c.ConversationStart, Profile: profile}, nil
}

// agentChanged tells the pages reading the parent turn that its agent's steps changed. A workflow run's agent has no turn, so its
// change names the agent's ID as the turn, which transcript.read {session, agent} gives as its one turn's ID.
func (s *Service) agentChanged(caller contract.Principal, session store.Session, agent store.Agent) {
	if event, err := s.event(session.Room, caller, contract.TranscriptChanged{Session: session.ID, Turn: agentTurnID(agent)}); err == nil {
		s.live.Publish(session.Room, event, true)
	}
}

// AgentStarted records where the agent's turn lies in the session's transcript, once its box has opened it.
func (s *Service) AgentStarted(ctx context.Context, caller contract.Principal, req contract.AgentStartedRequest) (contract.AgentStartedResponse, *contract.Error) {
	agent, session, problem := s.agentOf(ctx, caller, req.ID)
	if problem != nil {
		return contract.AgentStartedResponse{}, problem
	}
	if req.Offset < 0 || !filepath.IsLocal(req.Transcript) {
		return contract.AgentStartedResponse{}, invalid("transcript path must be local and offset must not be negative")
	}
	if err := s.store.AgentFile(ctx, caller.Session, req.ID, req.Transcript, req.Offset); err != nil {
		return contract.AgentStartedResponse{}, failure(err)
	}
	s.agentChanged(caller, session, agent)
	return contract.AgentStartedResponse{}, nil
}

// AgentEnded records the box's answer for a workflow agent turn.
func (s *Service) AgentEnded(ctx context.Context, caller contract.Principal, req contract.AgentEndedRequest) (contract.AgentEndedResponse, *contract.Error) {
	agent, session, problem := s.agentOf(ctx, caller, req.ID)
	if problem != nil {
		return contract.AgentEndedResponse{}, problem
	}
	if err := s.store.EndAgent(ctx, caller.Session, req, s.now()); err != nil {
		return contract.AgentEndedResponse{}, failure(err)
	}
	s.agentChanged(caller, session, agent)
	return contract.AgentEndedResponse{}, nil
}

// AgentPost is an in-box agent's post, which reaches the session whose box it runs in as an input. The box uploaded its files.
func (s *Service) AgentPost(ctx context.Context, caller contract.Principal, req contract.AgentPostRequest) (contract.AgentPostResponse, *contract.Error) {
	agent, session, problem := s.agentOf(ctx, caller, req.ID)
	if problem != nil {
		return contract.AgentPostResponse{}, problem
	}
	if strings.TrimSpace(req.Text) == "" && req.Data == "" && len(req.Attachments) == 0 {
		return contract.AgentPostResponse{}, invalid("post text, data or a file is required")
	}
	if len(req.Attachments) > 16 {
		return contract.AgentPostResponse{}, invalid("a post can carry at most 16 attachments")
	}
	for _, file := range req.Attachments {
		if _, problem := s.postFile(ctx, caller, session.Room, file.SHA256, "attachment not found"); problem != nil {
			return contract.AgentPostResponse{}, problem
		}
	}
	via, err := s.store.WorkflowAgentVia(ctx, agent)
	if errors.Is(err, store.ErrNotFound) {
		return contract.AgentPostResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "agent no longer owns this node"}
	}
	if err != nil {
		return contract.AgentPostResponse{}, failure(err)
	}
	via.Label = harness.Mask(via.Label)
	if name := harness.Mask(agent.Name); via.Label == "" {
		via.Label = name
	} else if name != via.Label {
		via.Label += " (" + name + ")"
	}
	return contract.AgentPostResponse{}, s.ownerInput(ctx, session, via, contract.PostRequest{Text: req.Text, Data: req.Data, Attachments: req.Attachments})
}

// stopOrphanedAgents retires any non-workflow turns when an older box reconnects.
func (s *Service) stopOrphanedAgents(ctx context.Context, session contract.SessionID) {
	running, err := s.store.RunningLegacyAgents(ctx, session)
	if err != nil {
		slog.Warn("running agents", "session", session, "err", err)
		return
	}
	for _, agent := range running {
		s.sendAgent(session, contract.AgentStop{ID: agent.ID})
		if err := s.store.EndAgent(ctx, session, contract.AgentEndedRequest{ID: agent.ID, Outcome: contract.TurnStopped, Abandoned: true}, s.now()); err != nil {
			slog.Warn("stop orphaned agent", "agent", agent.ID, "err", err)
		}
	}
}

// agentTurnID is the turn an agent's steps show under: its parent's turn, or, for a run's agent, a turn named by the agent's ID.
func agentTurnID(agent store.Agent) contract.TurnID {
	if agent.Turn == "" {
		return contract.TurnID(agent.ID)
	}
	return agent.Turn
}
