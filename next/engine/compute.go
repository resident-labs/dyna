package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
)

// computeLost is how long a call waits for its box to connect again before its outcome is unknown. A box channel comes back
// within seconds of an engine deploy or a reconnect.
const computeLost = 2 * time.Minute

// keptSettled bounds the turns a session remembers as ended in compute, whose late calls are refused.
const keptSettled = 64

// computeCalls are the compute calls the engine has asked of boxes and not yet had answered: the only queue. A box channel's
// loop takes from it, in the order the calls were made, each call it has not sent, so a call outlives the channel it went out
// on and goes out again on the next one until the box answers, and the box runs a tool call once. A box of another workspace
// refuses it.
type computeCalls struct {
	mu       sync.Mutex
	sessions map[contract.SessionID]*computeQueue
}

// computeQueue is one session's compute calls.
type computeQueue struct {
	made    uint64
	pending map[string]*computePending
	settled []contract.TurnID // the latest turns that ended in compute, oldest first: none of their calls goes out again
}

type computePending struct {
	call   contract.ComputeCall
	made   uint64                             // its place in the session's order
	sent   *live.Channel                      // the channel it last went out on, nil while unsent
	answer chan contract.ComputeAnswerRequest // nil for a cancel, which nothing waits for
	ended  bool                               // its turn ended in compute: it goes out no more
}

// add queues a call in the session's order.
func (q *computeQueue) add(p *computePending) {
	q.made++
	p.made = q.made
	q.pending[p.call.ID] = p
}

// queue is the session's queue, made when the session has none: only a call made for a live session makes one. The caller
// holds mu.
func (c *computeCalls) queue(session contract.SessionID) *computeQueue {
	if c.sessions == nil {
		c.sessions = map[contract.SessionID]*computeQueue{}
	}
	q := c.sessions[session]
	if q == nil {
		q = &computeQueue{pending: map[string]*computePending{}}
		c.sessions[session] = q
	}
	return q
}

// computePending counts the session's compute calls that have no answer yet.
func (s *Service) computePending(session contract.SessionID) int {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	if q := s.computeCalls.sessions[session]; q != nil {
		return len(q.pending)
	}
	return 0
}

// queuedCompute snapshots the queue in order; each call is admitted only when
// the channel is ready to send it. A previous send can block across a deadline.
func (s *Service) queuedCompute(session contract.SessionID, channel *live.Channel) []*computePending {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	q := s.computeCalls.sessions[session]
	if q == nil {
		return nil
	}
	var pending []*computePending
	for _, p := range q.pending {
		if p.sent != channel && !p.ended {
			pending = append(pending, p)
		}
	}
	slices.SortFunc(pending, func(a, b *computePending) int { return cmp.Compare(a.made, b.made) })
	return pending
}

func (s *Service) takeCompute(ctx context.Context, session contract.SessionID, channel *live.Channel, p *computePending) bool {
	var problem *contract.Error
	// A cancellation or Jobs call settles work; a turnless MCP bootstrap
	// only establishes the server session or lists tools.
	if !p.call.Jobs && p.call.Cancel == "" && p.call.Turn != "" {
		problem = s.CheckRuntimeAdmission(ctx, session)
	}
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	q := s.computeCalls.sessions[session]
	if ctx.Err() != nil || q == nil || q.pending[p.call.ID] != p || p.ended {
		return false
	}
	if problem != nil {
		if p.sent == nil {
			delete(q.pending, p.call.ID)
			p.answer <- contract.ComputeAnswerRequest{ID: p.call.ID, Error: problem}
		} else {
			// Never replay it, but keep its answer open until Jobs joins the turn.
			p.ended = true
		}
		return false
	}
	p.sent = channel
	return true
}

// compute asks the session's box to do one thing and waits for its answer. A call of a turn that ended in compute is refused,
// and a Jobs call ends its turn there. A call the caller gives up on, or that waits out a disconnect, is retired before it
// returns: it never goes out after.
func (s *Service) compute(ctx context.Context, session contract.SessionID, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	call.ID = "compute_" + rand.Text()
	p := &computePending{call: call, answer: make(chan contract.ComputeAnswerRequest, 1)}
	handle, problem := s.lockSession(ctx, session)
	if problem != nil {
		return contract.ComputeAnswerRequest{}, problem
	}
	s.computeCalls.mu.Lock()
	q := s.computeCalls.queue(session)
	if !call.Jobs && slices.Contains(q.settled, call.Turn) {
		s.computeCalls.mu.Unlock()
		handle.Unlock()
		return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrStale, Message: "the turn ended, so this call did not run"}
	}
	if call.Jobs && !slices.Contains(q.settled, call.Turn) {
		q.settle(call.Turn)
	}
	q.add(p)
	s.computeCalls.mu.Unlock()
	if channel := handle.Channel(); channel != nil {
		channel.WakeCompute()
	}
	handle.Unlock()
	ticks := time.NewTicker(5 * time.Second)
	defer ticks.Stop()
	var away time.Time // since when no box channel has been connected, zero while one is
	for {
		select {
		case answer := <-p.answer:
			return answer, answer.Error
		case <-ctx.Done():
			if answer, answered, _ := s.retireCompute(ctx, session, p); answered {
				return answer, answer.Error
			}
			return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "the call was abandoned: " + ctx.Err().Error()}
		case now := <-ticks.C:
			if connected, _ := handle.Connected(); connected {
				away = time.Time{}
				continue
			}
			if away.IsZero() {
				away = now
			}
			if now.Sub(away) < computeLost {
				continue
			}
			answer, answered, sent := s.retireCompute(ctx, session, p)
			switch {
			case answered:
				return answer, answer.Error
			case sent:
				return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "compute disconnected while the call ran, so its outcome is unknown"}
			}
			return contract.ComputeAnswerRequest{}, &contract.Error{Code: contract.ErrUnavailable, Message: "compute is not connected, so the call did not run"}
		}
	}
}

// settle ends a turn in compute: none of its calls goes out after. One that never went out is retired and its caller told
// it did not run; one that did waits for its answer, which the box sends before the turn's jobs.
func (q *computeQueue) settle(turn contract.TurnID) {
	if q.settled = append(q.settled, turn); len(q.settled) > keptSettled {
		q.settled = q.settled[1:]
	}
	for _, p := range q.pending {
		if p.call.Turn != turn || p.answer == nil || p.call.Jobs {
			continue
		}
		if p.sent != nil {
			p.ended = true
			continue
		}
		delete(q.pending, p.call.ID)
		p.answer <- contract.ComputeAnswerRequest{ID: p.call.ID, Error: &contract.Error{Code: contract.ErrStale, Message: "the turn ended before this call went out, so it did not run"}}
	}
}

// endCompute answers the turn's calls that went out and are still waiting once its Jobs call is answered or given up: their
// outcome is unknown. The box answers every call it got before the turn's jobs, so with an answer to them none is expected.
func (s *Service) endCompute(session contract.SessionID, turn contract.TurnID) {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	q := s.computeCalls.sessions[session]
	if q == nil {
		return
	}
	for _, p := range q.pending {
		if p.call.Turn == turn && p.ended {
			delete(q.pending, p.call.ID)
			p.answer <- contract.ComputeAnswerRequest{ID: p.call.ID, Error: &contract.Error{Code: contract.ErrStale, Message: "the turn ended with no answer to this call from compute, so its outcome is unknown"}}
		}
	}
}

// retireCompute takes a call its caller stops waiting for out of the queue. It reports the answer when one came first, and
// otherwise whether the call went out. A cancel it leaves goes to the connected box now, or to the next.
func (s *Service) retireCompute(ctx context.Context, session contract.SessionID, p *computePending) (answer contract.ComputeAnswerRequest, answered, sent bool) {
	s.computeCalls.mu.Lock()
	q := s.computeCalls.sessions[session]
	if q == nil || q.pending[p.call.ID] != p {
		s.computeCalls.mu.Unlock()
		return <-p.answer, true, true
	}
	sent = p.sent != nil
	delete(q.pending, p.call.ID)
	// A lost link abandons this request, not the worker's call. Its next
	// request joins the same call in the box. Stopping a turn still cancels
	// the call here or when the box seals the turn.
	if sent && p.call.Tool != nil && context.Cause(ctx) != provider.ErrLinkLost {
		q.add(&computePending{call: contract.ComputeCall{ID: "compute_" + rand.Text(), Workspace: p.call.Workspace, Scope: p.call.Scope, Turn: p.call.Turn, Cancel: p.call.Tool.Call}})
	}
	s.computeCalls.mu.Unlock()
	if handle, ok := s.lookupSession(session); ok {
		if channel := handle.Channel(); channel != nil {
			channel.WakeCompute()
		}
		handle.Unlock()
	}
	return contract.ComputeAnswerRequest{}, false, sent
}

// closeCompute retires a closed session's queue: no call of it goes out after. A caller whose call never went out hears it
// did not run, and one whose call did that its outcome is unknown.
func (s *Service) closeCompute(session contract.SessionID) {
	s.computeCalls.mu.Lock()
	defer s.computeCalls.mu.Unlock()
	q := s.computeCalls.sessions[session]
	delete(s.computeCalls.sessions, session)
	if q == nil {
		return
	}
	for _, p := range q.pending {
		if p.answer == nil {
			continue
		}
		message := "the session closed before this call went out, so it did not run"
		if p.sent != nil {
			message = "the session closed while this call was out in compute, so its outcome is unknown"
		}
		p.answer <- contract.ComputeAnswerRequest{ID: p.call.ID, Error: &contract.Error{Code: contract.ErrNotFound, Message: message}}
	}
}

// ComputeAnswer hands a box's answer to the call waiting for it. An answer no call waits for, a late one, is dropped.
// One that carries the end of a job goes to the session as a waking notice instead: the box skipped the job's own notice.
func (s *Service) ComputeAnswer(ctx context.Context, caller contract.Principal, req contract.ComputeAnswerRequest) (contract.ComputeAnswerResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.ComputeAnswerResponse{}, forbidden()
	}
	s.computeCalls.mu.Lock()
	waiting := false
	if q := s.computeCalls.sessions[caller.Session]; q != nil {
		var p *computePending
		if p, waiting = q.pending[req.ID]; waiting {
			delete(q.pending, req.ID)
			if p.answer != nil {
				p.answer <- req
			}
		}
	}
	s.computeCalls.mu.Unlock()
	if waiting || req.Tool == nil || len(req.Tool.Content) == 0 {
		return contract.ComputeAnswerResponse{}, nil
	}
	var end struct {
		WakeSkipped bool `json:"wake_skipped"`
	}
	// job says so in its structured result, and a script that read a job's end in its details. Another tool's need not be an object.
	_ = json.Unmarshal(req.Tool.Structured, &end)
	if !end.WakeSkipped {
		_ = json.Unmarshal(req.Tool.Details, &end)
	}
	if !end.WakeSkipped {
		return contract.ComputeAnswerResponse{}, nil
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return contract.ComputeAnswerResponse{}, failure(err)
	}
	event, err := s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: "A job ended, and the job output answer with its end may not have reached you:\n" + req.Tool.Content[0].Text, ClientID: "job-answer:" + req.ID})
	if err != nil {
		return contract.ComputeAnswerResponse{}, failure(err)
	}
	if err := s.store.WakeWithNotice(ctx, event, session.ID); err != nil {
		return contract.ComputeAnswerResponse{}, failure(err)
	}
	return contract.ComputeAnswerResponse{}, nil
}

// computeJobs ends a turn whose harness runs elsewhere in its compute and reads the jobs still running there. None of the
// turn's calls goes out after: one still queued did not run. The box stops waiting for the turn's calls it runs, and answers
// only once every answer of the turn's calls has returned, so the jobs it names are all the turn left. ctx bounds the wait:
// a caller reporting over HTTP keeps it short and retries, one settling a failure lets the compute channel's lifetime bound
// it. It fails when ctx ends first or the box is not the workspace's, and then the turn is not settled.
func (s *Service) computeJobs(ctx context.Context, session contract.SessionID, workspace string, turn contract.TurnID) (jobs, hostJobs []contract.ShellJobID, err error) {
	answer, problem := s.compute(ctx, session, contract.ComputeCall{Workspace: workspace, Turn: turn, Jobs: true})
	s.endCompute(session, turn)
	if problem != nil {
		return nil, nil, errors.New(problem.Message)
	}
	return answer.Jobs, answer.HostJobs, nil
}

// Compute hands one call of a runtime conversation's turn to the session's box: the conversation's workspace, so a replaced box
// refuses it, and the session's own checkout. An agent gets only its frozen workspace grant.
func (s *Service) Compute(ctx context.Context, c private.Conversation, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	if call.Turn != "" {
		if problem := s.CheckRuntimeAdmission(ctx, c.Session); problem != nil {
			return contract.ComputeAnswerRequest{}, problem
		}
	}
	call.Workspace, call.Scope = c.Workspace, contract.ToolScope{}
	if c.Agent != "" {
		scope, problem := s.agentToolScope(ctx, c, call.Turn)
		if problem != nil {
			return contract.ComputeAnswerRequest{}, problem
		}
		call.Scope = scope
	}
	answer, problem := s.compute(ctx, c.Session, call)
	if problem != nil || c.Agent != "" {
		return answer, problem
	}
	if call.Tool != nil && call.Tool.Tool == "read" && answer.Tool != nil {
		if err := s.rememberSkill(ctx, c, *call.Tool, *answer.Tool); err != nil {
			return answer, failure(err)
		}
	}
	if call.Context {
		// Only the engine supplies restored skill instructions.
		answer.Context = slices.DeleteFunc(answer.Context, func(section contract.ContextSection) bool { return section.Key == contract.ContextLoadedSkills })
		sections, p := s.loadedSkills(ctx, c, false)
		if p != nil {
			return answer, p
		}
		answer.Context = append(answer.Context, sections...)
	}
	return answer, nil
}
