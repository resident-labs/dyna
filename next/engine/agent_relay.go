package engine

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// ACP agents need an isolated provider worker and compute-only workspace.
// A legacy host sign-in does not enable them.
func (s *Service) agentAgyAvailable(ctx context.Context) bool {
	snapshot, err := s.store.ProviderActivations(ctx)
	return err == nil && snapshot.Providers[contract.ProviderAgy].State == contract.ProviderActive
}

// Resolve under the same profile lock as session dispatch. Retry only the
// admission transaction, never a prompt, if a switch won the race.
func (s *Service) admitAgent(ctx context.Context, session store.Session, req contract.AgentDispatchRequest, generation string) (store.Conversation, *contract.Error) {
	var zero store.Conversation
	name := req.Turn.Profile.Name
	for {
		var bound store.Conversation
		var problem *contract.Error
		err := s.withConversationProfile(name, func(snapshot conversationProfile) error {
			snapshot.Agent = true
			admission, err := s.providerGate.admitModel(ctx, session, snapshot.admitTarget)
			if err != nil {
				return err
			}
			if admission.Hold != "" {
				problem = &contract.Error{Code: contract.ErrUnavailable, Message: "agent provider held: " + string(admission.Hold)}
				return nil
			}
			if snapshot.Harness == contract.HarnessAgy && admission.Activation.Provider != contract.ProviderAgy {
				problem = invalid("the isolated Antigravity runtime is not active")
				return nil
			}
			bound, err = s.store.DispatchAgent(ctx, session.ID, req, generation, admission, snapshot.Harness, snapshot.CompactTokens)
			return err
		})
		if problem != nil {
			return zero, problem
		}
		if errors.Is(err, store.ErrAdmissionStale) {
			continue
		}
		if errors.Is(err, store.ErrAgentPlacement) {
			return zero, invalid(err.Error())
		}
		if err != nil {
			return zero, failure(err)
		}
		return bound, nil
	}
}

// One attempt, independent of how many times compute reconnects to await it.
// The digest covers the original, unmodified request including its workspace.
type agentRelay struct {
	id       contract.AgentID
	session  contract.SessionID
	digest   [32]byte
	ctx      context.Context
	cancel   context.CancelFunc
	messages chan contract.BoxMessage
	endMu    sync.Mutex
	ended    chan contract.AgentEndedRequest
	done     chan struct{} // publishes answer and problem
	answer   contract.AgentDispatchResponse
	problem  *contract.Error

	// Under agentRelays.mu.
	waiters int
	ready   bool
	expiry  *time.Timer
	// Non-nil only between an unbroken series of pre-admission refusals
	// and the next launch attempt (or the refusal's terminal commit).
	stopWait context.CancelFunc
}

type agentRelays struct {
	mu     sync.Mutex
	remote map[contract.AgentID]*agentRelay
}

func (r *agentRelays) relay(id contract.AgentID) *agentRelay {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.remote[id]
}

func (r *agentRelays) ready(session contract.SessionID) map[contract.AgentID]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make(map[contract.AgentID]bool)
	for id, relay := range r.remote {
		if relay.session == session && relay.ready {
			ids[id] = true
		}
	}
	return ids
}

func (r *agentRelays) join(ctx context.Context, session contract.SessionID, id contract.AgentID, digest [32]byte, dispatched bool) (*agentRelay, bool, *contract.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if relay := r.remote[id]; relay != nil {
		if relay.session != session || relay.digest != digest {
			return nil, false, forbidden()
		}
		if relay.answer.Result == nil && relay.expiry != nil {
			relay.expiry.Stop()
			relay.expiry = nil
		}
		relay.waiters++
		return relay, false, nil
	}
	if dispatched {
		return nil, false, &contract.Error{Code: contract.ErrConflict, Message: "the agent was interrupted and its answer is unavailable; check the workspace before repeating work"}
	}
	if r.remote == nil {
		r.remote = make(map[contract.AgentID]*agentRelay)
	}
	ctx, cancel := context.WithCancel(ctx)
	relay := &agentRelay{id: id, session: session, digest: digest, ctx: ctx, cancel: cancel, waiters: 1,
		messages: make(chan contract.BoxMessage, 18), ended: make(chan contract.AgentEndedRequest, 1), done: make(chan struct{})}
	r.remote[id] = relay
	return relay, true, nil
}

func (r *agentRelays) leave(relay *agentRelay) {
	r.mu.Lock()
	defer r.mu.Unlock()
	relay.waiters--
	if relay.waiters != 0 || relay.ctx.Err() != nil {
		return
	}
	// Zero turn timeout is allowed, but not an unbounded orphan. A timer
	// already firing when a new request joins must not cut its link.
	var timer *time.Timer
	timer = time.AfterFunc(computeLost, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if relay.expiry == timer {
			relay.cancel()
		}
	})
	relay.expiry = timer
}

func (r *agentRelays) finish(relay *agentRelay, answer contract.AgentDispatchResponse, problem *contract.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	relay.cancel()
	if relay.expiry != nil {
		relay.expiry.Stop()
	}
	relay.ready = false
	relay.stopWait = nil
	relay.messages = nil // retain only the answer, not undelivered input
	relay.answer, relay.problem = answer, problem
	close(relay.done)
	if answer.Result == nil {
		delete(r.remote, relay.id)
		return
	}
	// The HTTP response can be lost even after the worker has its ACK.
	// Keep the answer through node settlement, with a limit if compute died.
	relay.expiry = time.AfterFunc(computeLost, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.remote[relay.id] == relay {
			delete(r.remote, relay.id)
		}
	})
}

func (r *agentRelays) forget(id contract.AgentID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if relay := r.remote[id]; relay != nil && relay.answer.Result != nil {
		relay.expiry.Stop()
		delete(r.remote, id)
	}
}

func (s *Service) AgentControl(_ context.Context, caller contract.Principal, req contract.AgentControlRequest) (contract.AgentControlResponse, *contract.Error) {
	var out contract.AgentControlResponse
	s.relays.mu.Lock()
	defer s.relays.mu.Unlock()
	relay := s.relays.remote[req.ID]
	if caller.Kind != contract.PrincipalSession || relay == nil || relay.session != caller.Session {
		return out, forbidden()
	}
	if !relay.ready || relay.ctx.Err() != nil {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "agent turn is not accepting input"}
	}
	// One prompt, up to sixteen steers during a link gap, and always room
	// for the stop. No further messages can follow it.
	var body contract.BoxMessageBody = contract.Workflow2Steer{Text: req.Text}
	if req.Stop {
		relay.ready = false
		if relay.stopWait != nil {
			relay.stopWait()
			return out, nil
		}
		body = contract.AgentStop{ID: req.ID}
	} else if len(relay.messages) >= cap(relay.messages)-1 {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "agent input queue full"}
	}
	relay.messages <- contract.BoxMessage{Body: body}
	return out, nil
}

// The next channel takes its own snapshot if this one is gone or replaced.
func (s *Service) wakeAgentReady(session contract.SessionID) {
	handle, ok := s.live.LookupSession(session)
	if !ok || !handle.Lock() {
		return
	}
	channel := handle.Channel()
	handle.Unlock()
	if channel != nil {
		channel.WakeAgentReady()
	}
}

// serveAgentLink keeps one FIFO for the whole attempt. Only uninterrupted
// capacity refusals prove that no worker has accepted this start. After any
// other outcome, only the normal strict reconnect rules apply.
func (s *Service) serveAgentLink(link, retries context.Context, relay *agentRelay, target runtimeTarget, timeout time.Duration) *contract.AgentEndedRequest {
	// A settled session keeps its link for two minutes before the worker
	// can park. Bound this queue even for an agent with no turn deadline.
	budget := 5 * time.Minute
	if timeout > 0 {
		budget = min(budget, timeout)
	}
	admission, cancel := context.WithTimeout(retries, budget)
	defer cancel()
	var capacity runtimeCapacityRetry
	err := target.serve(link, relay.messages)
	for errors.Is(err, providerhost.ErrCapacity) {
		s.relays.mu.Lock()
		relay.stopWait = cancel
		if !relay.ready {
			cancel() // stop raced the refusal
		}
		s.relays.mu.Unlock()
		more := capacity.wait(admission)
		// Linearize a stop with the decision to launch again. Once the
		// decision wins, a stop goes through the worker's normal FIFO.
		s.relays.mu.Lock()
		if !more || admission.Err() != nil || !relay.ready {
			relay.ready = false
			s.relays.mu.Unlock()
			if errors.Is(admission.Err(), context.Canceled) {
				return &contract.AgentEndedRequest{ID: relay.id, Outcome: contract.TurnStopped}
			}
			return &contract.AgentEndedRequest{ID: relay.id, Outcome: contract.TurnFailed, Error: "the provider runtime stayed full; this agent did not start"}
		}
		relay.stopWait = nil
		s.relays.mu.Unlock()
		err = target.serve(link, relay.messages)
	}
	var retry runtimeLinkRetry
	for retry.wait(retries, err) {
		err = target.serve(link, relay.messages)
	}
	return nil
}

func (s *Service) runRemoteAgent(relay *agentRelay, caller contract.Principal, turn contract.AgentTurn, target runtimeTarget) contract.AgentEndedRequest {
	ctx := relay.ctx
	defer s.reapWorkers()
	s.relays.mu.Lock()
	select {
	case answer := <-relay.ended:
		s.relays.mu.Unlock()
		return answer
	default:
	}
	relay.messages <- contract.BoxMessage{Body: turn}
	relay.ready = true
	s.relays.mu.Unlock()
	result := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true, Error: "the agent's provider stream is unavailable"}
	if target.serve != nil {
		s.wakeAgentReady(caller.Session)
		link, cancel := context.WithCancel(ctx)
		// Reattach to the same claim and consume the same channel. Neither a
		// prompt nor a control already taken from it can safely be repeated.
		retries, stopRetries := context.WithCancel(link)
		defer stopRetries()
		gone := make(chan struct{})
		duration := time.Duration(turn.TimeoutMS) * time.Millisecond
		var refused *contract.AgentEndedRequest
		go func() {
			defer close(gone)
			refused = s.serveAgentLink(link, retries, relay, target, duration)
		}()
		var timeout <-chan time.Time
		if duration > 0 {
			timer := time.NewTimer(duration + 10*time.Second)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case answer := <-relay.ended:
			stopRetries()
			// The worker closes its channel after the terminal acknowledgement.
			// Closing our link first would race its receipt of that acknowledgement.
			select {
			case <-gone:
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			cancel()
			<-gone
			return answer
		case <-ctx.Done():
			result.Outcome = contract.TurnStopped
		case <-timeout:
			result.Error = "the agent's provider did not settle"
		case <-gone:
			result.Error = "the agent's provider disconnected; its result is unknown"
		}
		cancel()
		<-gone
		if refused != nil {
			result = *refused
		}
		// A completed report racing stream teardown is still authoritative.
		select {
		case answer := <-relay.ended:
			return answer
		default:
		}
	}
	// Only an ambiguous disconnect abandons the binding. A clean capacity
	// refusal keeps the parked name available to the next attempt.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), computeLost+5*time.Second)
	defer cancel()
	if _, problem := s.AgentEnded(settle, caller, result); problem != nil {
		result.Outcome = contract.TurnFailed
		result.Error = "the agent could not settle; its result is unknown: " + problem.Message
	}
	relay.endMu.Lock()
	defer relay.endMu.Unlock()
	select {
	case answer := <-relay.ended:
		return answer
	default:
		return result
	}
}
