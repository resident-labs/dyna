package engine

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness"
)

var (
	// agentTimeout is how long a call waits for an in-box agent's answer. Variables, so that a test need not wait them out.
	agentTimeout = 15 * time.Minute
	// agentStopWait is how long a call waits for the text of an agent it stopped.
	agentStopWait = 10 * time.Second
	// agentBoxCheck is how often a call looks whether the box the agent runs in is still there.
	agentBoxCheck = 2 * time.Second
)

// agentSpec is one turn of an in-box agent. Its tools are the read-only list: the engine asks for no other.
type agentSpec struct {
	ID           contract.AgentID
	Name         string
	Profile      contract.WorkflowProfile
	Instructions string
	Persist      bool
	Orient       bool
	FreshPrompt  string
	Prompt       string
}

// agentCause says why a call stopped waiting before the agent finished, or is empty when it finished.
type agentCause string

const (
	agentCancelled agentCause = "cancelled" // the caller's own turn was stopped
	agentTimedOut  agentCause = "timeout"
	agentBoxGone   agentCause = "box" // the box went away, and the agent with it
)

// agentResult is what the agent said, or the text it had when it was stopped.
type agentResult struct {
	contract.AgentEndedRequest
	Cause agentCause
}

// agentRun is a call waiting for its agent.
type agentRun struct {
	session contract.SessionID
	ended   chan contract.AgentEndedRequest
}

// agentRuns are the calls waiting, by agent ID.
type agentRuns struct {
	mu     sync.Mutex
	runs   map[contract.AgentID]*agentRun
	remote map[contract.AgentID]*agentRelay
}

func (r *agentRuns) add(id contract.AgentID, run *agentRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[contract.AgentID]*agentRun)
	}
	r.runs[id] = run
}

func (r *agentRuns) get(id contract.AgentID) *agentRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[id]
}

func (r *agentRuns) remove(id contract.AgentID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.runs, id)
}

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

// askAgent runs one turn of an in-box agent in the session's box, beside the session's running turn, and waits for its answer. It
// ends early on ctx, on the timeout and when the box goes away; it stops the agent unless the box is gone, and
// returns the text the agent had, which a stopped agent still sends.
func (s *Service) askAgent(ctx context.Context, session store.Session, spec agentSpec) (agentResult, error) {
	if session.Turn == "" {
		return agentResult{}, errors.New("the session has no running turn to file the agent under")
	}
	delivery, err := s.store.TurnDelivery(ctx, session.ID, session.Turn)
	if err != nil {
		return agentResult{}, err
	}
	run := &agentRun{session: session.ID, ended: make(chan contract.AgentEndedRequest, 1)}
	s.agents.add(spec.ID, run)
	defer s.agents.remove(spec.ID)
	if err := s.store.StartAgent(ctx, store.Agent{ID: spec.ID, Session: session.ID, Turn: session.Turn, Name: spec.Name, Started: s.now()}); err != nil {
		return agentResult{}, err
	}
	finish := func(ended contract.AgentEndedRequest, cause agentCause) (agentResult, error) {
		// Whatever ended the wait, the record ends too. A turn the box answered has ended already, and keeps its own end.
		if err := s.store.EndAgent(context.WithoutCancel(ctx), session.ID, ended, s.now()); err != nil {
			return agentResult{}, err
		}
		return agentResult{AgentEndedRequest: ended, Cause: cause}, nil
	}
	turn := contract.AgentTurn{ID: spec.ID, Name: spec.Name, Profile: spec.Profile, Tools: contract.AgentReadOnlyTools, Instructions: spec.Instructions, Persist: spec.Persist, Prompt: spec.Prompt, FreshPrompt: spec.FreshPrompt, Orient: spec.Orient, TimeoutMS: agentTimeout.Milliseconds(), Turn: session.Turn, Delivery: delivery}
	if !s.sendAgent(session.ID, turn) {
		_, err := finish(contract.AgentEndedRequest{ID: spec.ID, Outcome: contract.TurnFailed}, "")
		return agentResult{}, errors.Join(errors.New("the session's box is not connected"), err)
	}
	timeout := time.NewTimer(agentTimeout)
	defer timeout.Stop()
	check := time.NewTicker(agentBoxCheck)
	defer check.Stop()
	gone := 0
	var cause agentCause
	for cause == "" {
		select {
		case ended := <-run.ended:
			return finish(ended, "")
		case <-ctx.Done():
			cause = agentCancelled
		case <-timeout.C:
			cause = agentTimedOut
		case <-check.C:
			if box, err := s.store.Box(ctx, session.Box); err == nil && box.State != contract.BoxReady {
				gone++
			} else {
				gone = 0
			}
			if gone == 3 {
				cause = agentBoxGone
			}
		}
	}
	if cause != agentBoxGone && s.sendAgent(session.ID, contract.AgentStop{ID: spec.ID}) {
		select {
		case ended := <-run.ended:
			return finish(ended, cause)
		case <-time.After(agentStopWait):
		}
	}
	return finish(contract.AgentEndedRequest{ID: spec.ID, Outcome: contract.TurnStopped, Abandoned: true}, cause)
}

// agentOf finds the agent turn a box calls about, which must be its own.
func (s *Service) agentOf(ctx context.Context, caller contract.Principal, id contract.AgentID) (store.Agent, store.Session, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return store.Agent{}, store.Session{}, forbidden()
	}
	agent, err := s.store.Agent(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && agent.Session != caller.Session {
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
	generation, err := id("agent_", s.now())
	if err != nil {
		return response, failure(err)
	}
	bound, problem := s.admitAgent(ctx, session, req, generation)
	if problem != nil {
		return response, problem
	}
	turn := req.Turn
	turn.Conversation = &bound.ConversationStart
	turn.Profile = contract.WorkflowProfile{Name: req.Turn.Profile.Name, Model: bound.Model, ModelInstructions: prompt.ModelInstructions(bound.Model), CompactTokens: bound.CompactTokens}
	if bound.Activation.Provider == "" {
		return contract.AgentDispatchResponse{Conversation: bound.ConversationStart, Profile: turn.Profile}, nil
	}
	result := s.runRemoteAgent(ctx, caller, turn, s.runtimeTarget(session, turn.Key(), bound))
	return contract.AgentDispatchResponse{Result: &result}, nil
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

// AgentEnded is the box's answer for an agent turn. It reaches the call waiting for it; a call that gave up has no one to reach.
func (s *Service) AgentEnded(ctx context.Context, caller contract.Principal, req contract.AgentEndedRequest) (contract.AgentEndedResponse, *contract.Error) {
	agent, session, problem := s.agentOf(ctx, caller, req.ID)
	if problem != nil {
		return contract.AgentEndedResponse{}, problem
	}
	if err := s.store.EndAgent(ctx, caller.Session, req, s.now()); err != nil {
		return contract.AgentEndedResponse{}, failure(err)
	}
	if relay := s.agents.relay(req.ID); relay != nil {
		select {
		case relay.ended <- req:
		default:
		}
	}
	if run := s.agents.get(req.ID); run != nil {
		select {
		case run.ended <- req:
		default:
		}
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
	var via contract.WorkflowVia
	if agent.Run != "" {
		var err error
		via, err = s.store.WorkflowAgentVia(ctx, agent)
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
	}
	return contract.AgentPostResponse{}, s.ownerInput(ctx, session, via, contract.PostRequest{Text: req.Text, Data: req.Data, Attachments: req.Attachments})
}

// stopAgent tells the box to stop an agent no call waits for, and ends its row: the box's answer, if it comes, changes nothing.
func (s *Service) stopAgent(ctx context.Context, agent store.Agent) error {
	s.sendAgent(agent.Session, contract.AgentStop{ID: agent.ID})
	return s.store.EndAgent(ctx, agent.Session, contract.AgentEndedRequest{ID: agent.ID, Outcome: contract.TurnStopped, Abandoned: true}, s.now())
}

// stopOrphanedAgents stops the session's agent turns that still run in its box with no call waiting: the call died with the engine.
// A box asks it each time it connects, and a turn whose call is alive is left alone.
func (s *Service) stopOrphanedAgents(ctx context.Context, session contract.SessionID) {
	running, err := s.store.RunningAgents(ctx, session)
	if err != nil {
		slog.Warn("running agents", "session", session, "err", err)
		return
	}
	for _, agent := range running {
		// A workflow run's agent has no call waiting: its run's script joins it again, or the run's end stops it.
		if agent.Run != "" || s.agents.get(agent.ID) != nil {
			continue
		}
		if err := s.stopAgent(ctx, agent); err != nil {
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
