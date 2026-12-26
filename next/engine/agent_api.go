package engine

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/prompt"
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
	if caller.Kind != contract.PrincipalSession {
		return response, forbidden()
	}
	session, problem := s.callerSession(ctx, caller)
	if problem != nil {
		return response, problem
	}
	// Register before admission. No retry, including one racing the commit,
	// can allocate a second worker or resolve a changed profile.
	admission, links := s.runtime.ctx, s.runtime.links
	if admission == nil {
		admission = context.WithoutCancel(ctx)
		links = admission
	}
	for {
		attempt, err := s.store.AgentAttempt(ctx, session.ID, req)
		if errors.Is(err, store.ErrTurnConflict) {
			return response, forbidden()
		}
		if errors.Is(err, store.ErrNotFound) {
			return response, &contract.Error{Code: contract.ErrNotFound, Message: "agent attempt or workspace is no longer current"}
		}
		if err != nil {
			return response, failure(err)
		}
		// A slot can open before the first compute GET after an engine
		// restart. Wait on the original POST, not a relay that outlives its
		// caller. An admitted attempt can always rejoin or collect its answer.
		if !attempt.Dispatched {
			handle, p := s.lockSession(ctx, session.ID)
			if p != nil {
				return response, p
			}
			changed := handle.WaitForWorkspace()
			handle.Unlock()
			if changed != nil {
				select {
				case <-ctx.Done():
					return response, failure(ctx.Err())
				case <-changed:
					continue
				}
			}
			if ctx.Err() != nil {
				return response, failure(ctx.Err())
			}
		}
		relay, start, problem := s.relays.join(admission, links, session.ID, req.Turn.ID, attempt)
		if problem != nil {
			return response, problem
		}
		if relay == nil {
			return contract.AgentDispatchResponse{Result: attempt.Result}, nil
		}
		if start {
			go func() {
				answer, problem := s.dispatchAgent(relay, caller, session, req, attempt.Conversation)
				s.relays.finish(relay, answer, problem)
			}()
		}

		select {
		case <-ctx.Done():
			s.relays.leave(relay)
			return response, failure(ctx.Err())
		case <-relay.done:
			s.relays.leave(relay)
			if relay.problem == workspaceChangedBeforeBinding {
				continue
			}
			return relay.answer, relay.problem
		}
	}
}

// Internal only. Never retry an ambiguous worker response, only a workspace
// change observed between the caller's wait and the binding transaction.
var workspaceChangedBeforeBinding = &contract.Error{Code: contract.ErrUnavailable, Message: "workspace disconnected before agent binding"}

func (s *Service) dispatchAgent(relay *agentRelay, caller contract.Principal, session store.Session, req contract.AgentDispatchRequest, bound store.Conversation) (contract.AgentDispatchResponse, *contract.Error) {
	var response contract.AgentDispatchResponse
	if bound.Activation.Provider == "" {
		generation, err := id("agent_", s.now())
		if err != nil {
			return response, failure(err)
		}
		var problem *contract.Error
		bound, problem = s.bindAgent(relay, session, req, generation)
		if problem != nil {
			return response, problem
		}
	}
	turn := req.Turn
	turn.Conversation = &bound.ConversationStart
	turn.Profile = contract.WorkflowProfile{Name: req.Turn.Profile.Name, Model: bound.Model, ModelInstructions: prompt.ModelInstructions(bound.Model), CompactTokens: bound.CompactTokens, Codemode: s.agentCodemode(session.ID, req.Turn.Profile.Name)}
	if bound.Activation.Provider == "" {
		return contract.AgentDispatchResponse{Conversation: bound.ConversationStart, Profile: turn.Profile}, nil
	}
	target := s.runtimeTarget(session, turn.Key(), bound)
	if relay.rejoin {
		// The binding is authoritative even after a profile edit. A replaced
		// activation cannot serve it. ClaimWorker checks again at launch.
		if _, _, err := s.store.CheckConversation(relay.ctx, target.binding, private.Pin{Turn: bound.Turn}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// A report without a relay may have committed since the lookup.
				if latest, err := s.store.AgentAttempt(relay.ctx, session.ID, req); err == nil && latest.Result != nil {
					return contract.AgentDispatchResponse{Result: latest.Result}, nil
				}
			}
			return response, conversationProblem(err)
		}
	}
	result := s.runRemoteAgent(relay, caller, turn, target)
	if result.ID == "" {
		return response, failure(context.Canceled)
	}
	return contract.AgentDispatchResponse{Result: &result}, nil
}

// Serialize the binding and its provider proof with the terminal write.
// No host launch, backoff or jobs wait runs under this lock.
func (s *Service) bindAgent(relay *agentRelay, session store.Session, req contract.AgentDispatchRequest, generation string) (store.Conversation, *contract.Error) {
	relay.endMu.Lock()
	defer relay.endMu.Unlock()
	bound, problem := s.admitAgent(relay.retries, session, req, generation)
	relay.provider = problem == nil && bound.Activation.Provider != ""
	return bound, problem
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
	if agent.State != store.AgentRunning {
		return contract.AgentEndedResponse{}, nil
	}
	// Compute can give up before it sees agent.ready, even while the
	// manager is still deciding whether it has room. Stop further launches
	// before the jobs barrier; don't interrupt an already running worker.
	var pending <-chan struct{}
	s.relays.mu.Lock()
	relay := s.relays.remote[req.ID]
	unstarted := relay != nil && !relay.claimed && !relay.launched
	if relay != nil && (req.Abandoned || !relay.launched) {
		relay.ready = false
		relay.stopRetries()
		if relay.launched && agent.Transcript == "" {
			pending = relay.gone
		}
	}
	s.relays.mu.Unlock()
	if unstarted {
		// Only a confirmed provider binding has a launch decision here.
		// A local or unknown dispatch keeps the normal abandonment path.
		relay.endMu.Lock()
		provider := relay.provider
		relay.endMu.Unlock()
		if provider {
			return s.commitAgentEnd(ctx, caller, session, agent, req, relay)
		}
	}
	// The jobs barrier seals this attempt and joins its outstanding calls. The
	// agent never owns the session's job list. An abandoned dispatch can arrive
	// after the engine restarted, with no in-memory relay to tell us its workspace.
	workspace, err := s.store.AgentComputeWorkspace(ctx, session.ID, req.ID)
	if err != nil && !errors.Is(err, store.ErrWorkspaceChanged) {
		return contract.AgentEndedResponse{}, failure(err)
	}
	// A lost workspace still has to join a post already executing in the
	// engine. Even abandonment cannot race that post past the result.
	if workspace != "" || errors.Is(err, store.ErrWorkspaceChanged) {
		if e := s.sealRuntimeTools(ctx, session.ID, contract.TurnID(req.ID)); e != nil {
			return contract.AgentEndedResponse{}, failure(e)
		}
	}
	if workspace != "" {
		snapshot, cancel := context.WithTimeout(ctx, computeLost)
		_, _, err = s.computeJobs(snapshot, session.ID, workspace, contract.TurnID(req.ID))
		cancel()
	}
	if err != nil {
		// Refuse a clean result. After a lost link the attempt must still be
		// retired, never resumed or retried as if compute had done nothing.
		if !req.Abandoned {
			return contract.AgentEndedResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "the agent's compute calls did not settle"}
		}
		req.Outcome, req.Error = contract.TurnFailed, "the agent's compute result is unknown; check the workspace before repeating work"
	}
	if pending != nil {
		// The jobs reply can beat a racing capacity refusal. Give that
		// outstanding attach a bounded chance to prove it never started;
		// a live link or any ambiguous outcome still means abandonment.
		select {
		case <-pending:
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	if req.Abandoned {
		// A timed-out snapshot must not consume the opportunity to retire
		// the binding. The next named turn cannot reuse uncertain state.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	return s.commitAgentEnd(ctx, caller, session, agent, req, relay)
}

func (s *Service) commitAgentEnd(ctx context.Context, caller contract.Principal, session store.Session, agent store.Agent, req contract.AgentEndedRequest, relay *agentRelay) (contract.AgentEndedResponse, *contract.Error) {
	if relay != nil {
		// Publish the winning end before a concurrent link loss can report
		// abandonment in its place.
		relay.endMu.Lock()
		defer relay.endMu.Unlock()
		// A compute cancellation can only preserve a named binding when
		// this relay positively identified it as remote and never launched.
		s.relays.mu.Lock()
		if relay.provider && !relay.claimed && !relay.launched {
			req.Abandoned = false
		}
		s.relays.mu.Unlock()
	}
	changed, err := s.store.EndAgent(ctx, caller.Session, req, s.now())
	if err != nil {
		return contract.AgentEndedResponse{}, failure(err)
	}
	if !changed {
		return contract.AgentEndedResponse{}, nil
	}
	if relay == nil {
		// A dispatch can register while this report is joining compute.
		relay = s.relays.relay(req.ID)
	}
	if relay != nil {
		s.relays.mu.Lock()
		relay.ready = false
		// The workflow receives the ordinary failure, not a retry instruction.
		req.ModelRetryAfterSeconds = 0
		relay.ended <- req
		s.relays.mu.Unlock()
	} else if req.Abandoned {
		// The compute box can still report a lost dispatch after the engine
		// that owned its provider link is gone.
		s.reapWorkers()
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
		if _, problem := s.postFile(ctx, caller, session.Room, file.SHA256); problem != nil {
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
	return contract.AgentPostResponse{}, s.ownerInput(ctx, session, via, req.ID, contract.PostRequest{Text: req.Text, Data: req.Data, Attachments: req.Attachments})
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
		if _, err := s.store.EndAgent(ctx, session, contract.AgentEndedRequest{ID: agent.ID, Outcome: contract.TurnStopped, Abandoned: true}, s.now()); err != nil {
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
