package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
)

// computeLost is how long a call waits for its box to connect again before its outcome is unknown. A box channel comes back
// within seconds of an engine deploy or a reconnect.
const computeLost = 2 * time.Minute

// computeJobsWait bounds the read of a box's running jobs at a turn's end.
const computeJobsWait = 5 * time.Second

// computeCalls are the compute calls the engine has asked of boxes and not yet had answered, by session and call ID. A call
// outlives the box channel it went out on: a new channel of the same session sends it again, and the box runs a tool call
// once, so a reconnect neither loses it nor runs it twice. A box of another workspace refuses it.
type computeCalls struct {
	mu      sync.Mutex
	pending map[contract.SessionID]map[string]*computePending
}

type computePending struct {
	call    contract.ComputeCall
	sent    *live.Channel // the channel it last went out on, nil while unsent
	answer  chan contract.ComputeAnswerRequest
	waiting bool // a caller still waits for the answer
}

// computePending counts the session's compute calls that have no answer yet.
func (s *Service) computePending(session contract.SessionID) int {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	return len(s.computeCalls.pending[session])
}

// sendCompute sends the session's unanswered calls that have not gone out on channel. The caller holds the session lock and
// has made channel the session's.
func (s *Service) sendCompute(session contract.SessionID, channel *live.Channel) {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	for _, p := range s.computeCalls.pending[session] {
		if p.sent != channel && channel.SendCompute(p.call) {
			p.sent = channel
		}
	}
}

// compute asks the session's box to do one thing and waits for its answer. It sends no call to a box of another workspace,
// and a box refuses one itself. When ctx ends first, a tool call still running in the box is cancelled there.
func (s *Service) compute(ctx context.Context, session contract.SessionID, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	call.ID = "compute_" + rand.Text()
	p := &computePending{call: call, answer: make(chan contract.ComputeAnswerRequest, 1), waiting: true}
	handle, problem := s.lockSession(ctx, session)
	if problem != nil {
		return contract.ComputeAnswerRequest{}, problem
	}
	s.computeCalls.mu.Lock()
	if s.computeCalls.pending == nil {
		s.computeCalls.pending = map[contract.SessionID]map[string]*computePending{}
	}
	if s.computeCalls.pending[session] == nil {
		s.computeCalls.pending[session] = map[string]*computePending{}
	}
	s.computeCalls.pending[session][call.ID] = p
	if channel := handle.Channel(); channel != nil && channel.SendCompute(call) {
		p.sent = channel
	}
	s.computeCalls.mu.Unlock()
	handle.Unlock()
	defer s.forgetCompute(session, call.ID)
	ticks := time.NewTicker(5 * time.Second)
	defer ticks.Stop()
	var away time.Time // since when no box channel has been connected, zero while one is
	for {
		select {
		case answer := <-p.answer:
			if answer.Error != nil {
				return answer, answer.Error
			}
			return answer, nil
		case <-ctx.Done():
			if call.Tool != nil {
				s.cancelCompute(session, call)
			}
			return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "the call was abandoned: " + ctx.Err().Error()}
		case now := <-ticks.C:
			if connected, open := handle.Connected(); !open {
				return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
			} else if connected {
				away = time.Time{}
				continue
			}
			if away.IsZero() {
				away = now
			}
			if now.Sub(away) < computeLost {
				continue
			}
			s.computeCalls.mu.Lock()
			sent := p.sent != nil
			s.computeCalls.mu.Unlock()
			if !sent {
				return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "compute is not connected, so the call did not run"}
			}
			return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "compute disconnected while the call ran, so its outcome is unknown"}
		}
	}
}

func (s *Service) forgetCompute(session contract.SessionID, id string) {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	delete(s.computeCalls.pending[session], id)
	if len(s.computeCalls.pending[session]) == 0 {
		delete(s.computeCalls.pending, session)
	}
}

// cancelCompute asks the box to stop waiting for a tool call its caller gave up on. Nothing waits for the answer.
func (s *Service) cancelCompute(session contract.SessionID, call contract.ComputeCall) {
	cancel := contract.ComputeCall{ID: "compute_" + rand.Text(), Workspace: call.Workspace, Scope: call.Scope, Turn: call.Turn, Cancel: call.Tool.Call}
	handle, ok := s.lookupSession(session)
	if !ok {
		return
	}
	defer handle.Unlock()
	if channel := handle.Channel(); channel != nil {
		channel.SendCompute(cancel)
	}
}

// ComputeAnswer hands a box's answer to the call waiting for it. An answer no call waits for, a late one, is dropped.
func (s *Service) ComputeAnswer(_ context.Context, caller contract.Principal, req contract.ComputeAnswerRequest) (contract.ComputeAnswerResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.ComputeAnswerResponse{}, forbidden()
	}
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	if p, ok := s.computeCalls.pending[caller.Session][req.ID]; ok && p.waiting {
		p.waiting = false
		p.answer <- req
	}
	return contract.ComputeAnswerResponse{}, nil
}

// computeJobs reads the jobs running in the session's compute, for the end of a turn whose harness runs elsewhere. It fails
// when the box does not answer in time or is not the workspace's.
func (s *Service) computeJobs(ctx context.Context, session contract.SessionID, workspace string, turn contract.TurnID) (jobs, hostJobs []contract.ShellJobID, err error) {
	ctx, cancel := context.WithTimeout(ctx, computeJobsWait)
	defer cancel()
	answer, problem := s.compute(ctx, session, contract.ComputeCall{Workspace: workspace, Turn: turn, Jobs: true})
	if problem != nil {
		return nil, nil, errors.New(problem.Message)
	}
	return answer.Jobs, answer.HostJobs, nil
}

// Compute hands one call of a runtime conversation's turn to the session's box: the conversation's workspace, so a replaced box
// refuses it, and the session's own checkout. An agent gets only its frozen workspace grant.
func (s *Service) Compute(ctx context.Context, c private.Conversation, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	call.Workspace, call.Scope = c.Workspace, contract.ToolScope{}
	if c.Agent != "" {
		scope, problem := s.agentToolScope(ctx, c, call.Turn)
		if problem != nil {
			return contract.ComputeAnswerRequest{}, problem
		}
		call.Scope = scope
	}
	return s.compute(ctx, c.Session, call)
}
