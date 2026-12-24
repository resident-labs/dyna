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
func (s *Service) agyAvailable(ctx context.Context) bool {
	snapshot, err := s.store.ProviderActivations(ctx)
	return err == nil && snapshot.Providers[contract.ProviderAgy].Serving()
}

// Resolve under the same profile lock as session dispatch. Retry only the
// admission transaction, never a prompt, if a switch won the race.
func (s *Service) admitAgent(ctx context.Context, session store.Session, req contract.AgentDispatchRequest, generation string) (store.Conversation, *contract.Error) {
	var zero store.Conversation
	name := req.Turn.Profile.Name
	for {
		var bound store.Conversation
		var problem *contract.Error
		var wait <-chan struct{}
		err := s.withConversationProfile(name, func(snapshot conversationProfile) error {
			snapshot.Agent = true
			admission, err := s.providerGate.admitModel(ctx, session, snapshot.admitTarget)
			if err != nil {
				return err
			}
			if admission.Wait != nil {
				wait = admission.Wait
				return nil
			}
			if admission.Hold == contract.ProviderHoldAgyRetired {
				problem = invalid(contract.AgyLegacyRetired)
				return nil
			}
			if admission.Hold != "" {
				problem = &contract.Error{Code: contract.ErrUnavailable, Message: "agent provider held: " + string(admission.Hold)}
				return nil
			}
			if provider := acpProvider(snapshot.Harness); provider != "" && admission.Activation.Provider != provider {
				problem = invalid("the isolated ACP runtime is not active")
				return nil
			}
			// Only a new binding reaches here. Rejoining a running attempt or
			// collecting a settled answer must survive readiness loss.
			if !s.WorkspaceReady(session.ID) {
				problem = workspaceChangedBeforeBinding
				return nil
			}
			bound, err = s.store.DispatchAgent(ctx, session.ID, req, generation, admission, snapshot.Harness, snapshot.CompactTokens, s.now())
			return err
		})
		if refresh, ok := err.(store.AgentRefreshWait); ok {
			wait = refresh
		}
		if wait != nil {
			if err := s.waitProvider(ctx, wait); err != nil {
				return zero, failure(err)
			}
			continue
		}
		if problem != nil {
			return zero, problem
		}
		var load *catalogLoad
		if errors.As(err, &load) {
			select {
			case <-ctx.Done():
				return zero, failure(ctx.Err())
			case <-load.done:
				if load.err != nil {
					return zero, failure(load.err)
				}
				continue
			}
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
	id              contract.AgentID
	session         contract.SessionID
	digest          [32]byte
	rejoin, started bool
	claimed         bool // inherited generation claim, not proof this turn was admitted
	ctx             context.Context
	cancel          context.CancelFunc
	messages        chan contract.BoxMessage
	gone            chan struct{} // the remote link has returned

	retries     context.Context
	stopRetries context.CancelFunc

	endMu    sync.Mutex
	provider bool // positive binding proof, published under endMu
	ended    chan contract.AgentEndedRequest
	done     chan struct{} // publishes answer and problem
	answer   contract.AgentDispatchResponse
	problem  *contract.Error

	// Under agentRelays.mu.
	waiters int
	ready   bool
	expiry  *time.Timer
	// Launch decision for this turn. An inherited generation claim alone
	// does not admit a queued turn, nor can we rule out an earlier start.
	launched bool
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

func (r *agentRelays) join(admission, links context.Context, session contract.SessionID, id contract.AgentID, attempt store.AgentAttempt) (*agentRelay, bool, *contract.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if relay := r.remote[id]; relay != nil {
		if relay.session != session || relay.digest != attempt.Digest {
			return nil, false, forbidden()
		}
		if relay.answer.Result == nil && relay.expiry != nil {
			relay.expiry.Stop()
			relay.expiry = nil
		}
		relay.waiters++
		return relay, false, nil
	}
	if attempt.Result != nil {
		return nil, false, nil
	}
	if attempt.Dispatched && attempt.Conversation.Activation.Provider == "" {
		return nil, false, &contract.Error{Code: contract.ErrConflict, Message: "the agent was interrupted and its answer is unavailable; check the workspace before repeating work"}
	}
	if r.remote == nil {
		r.remote = make(map[contract.AgentID]*agentRelay)
	}
	// Only the live transport survives shutdown. A queued start or a
	// capacity retry must never use the extra time to launch another agent.
	ctx, closeLink := context.WithCancel(links)
	retries, stopRetries := context.WithCancel(admission)
	cancel := func() { stopRetries(); closeLink() }
	relay := &agentRelay{id: id, session: session, digest: attempt.Digest, rejoin: attempt.Dispatched, started: attempt.Started,
		provider: attempt.Dispatched, claimed: attempt.Claimed, launched: attempt.Started, ctx: ctx, cancel: cancel, waiters: 1,
		retries: retries, stopRetries: stopRetries, gone: make(chan struct{}),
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
		if !relay.launched {
			relay.stopRetries()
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

// agentStartRetries is how long an agent's start may keep failing before the agent does.
const agentStartRetries = 5 * time.Minute

// serveAgentLink keeps one FIFO for the whole attempt. Only uninterrupted
// pre-launch failures or refusals prove no worker accepted this start. After any
// other outcome, only the normal strict reconnect rules apply.
func (s *Service) serveAgentLink(link context.Context, relay *agentRelay, target runtimeTarget, timeout time.Duration) *contract.AgentEndedRequest {
	admission, cancel := context.WithCancelCause(relay.retries)
	defer cancel(nil)
	giveUp := func() { cancel(context.DeadlineExceeded) }
	if timeout > 0 {
		defer time.AfterFunc(timeout, giveUp).Stop()
	}
	// Bound the retries of a start that fails. Waiting in line for a full
	// provider is no failure, and only the agent's own timeout ends it.
	failing := time.AfterFunc(agentStartRetries, giveUp)
	defer failing.Stop()
	var place runtimeAdmission
	defer place.leave()
	var retry runtimeLinkRetry
	for {
		// The same decision covers the first launch and every retry. A
		// cancellation that wins here cannot leave a queued start behind.
		s.relays.mu.Lock()
		reconnecting := relay.launched
		if reconnecting {
			// Reconnects may still need to deliver a queued stop to a live
			// worker. They cannot restore proof that the prompt never ran.
			if relay.retries.Err() != nil {
				s.relays.mu.Unlock()
				return nil
			}
		} else if admission.Err() != nil || !relay.ready {
			relay.ready = false
			s.relays.mu.Unlock()
			// Even a refusal now cannot prove what the previous engine ran.
			end := &contract.AgentEndedRequest{ID: relay.id, Outcome: contract.TurnStopped, Abandoned: relay.claimed}
			if errors.Is(context.Cause(admission), context.DeadlineExceeded) {
				end.Outcome, end.Error = contract.TurnFailed, "provider admission timed out; this agent did not start"
				if relay.claimed {
					end.Error = "provider admission timed out; this agent's result is unknown"
				}
			}
			return end
		}
		relay.launched = true
		s.relays.mu.Unlock()
		place.reconnect = reconnecting
		err := target.serve(link, relay.messages, &place)
		// Only a capacity refusal keeps this agent's place in line.
		if !errors.Is(err, providerhost.ErrCapacity) {
			place.leave()
		}
		// A failed lookup or launch is retryable for a while. Lost runtime
		// identity is terminal even if discovered before starting the link
		// process.
		unopened := errors.Is(err, providerhost.ErrLinkNotStarted) && !errors.Is(err, providerhost.ErrRuntimeLost)
		if reconnecting || (!unopened && !errors.Is(err, providerhost.ErrCapacity)) {
			if !retry.wait(relay.retries, err) {
				return nil
			}
			continue
		}
		s.relays.mu.Lock()
		relay.launched = false
		if !relay.ready {
			cancel(nil) // stop raced the refusal
		}
		s.relays.mu.Unlock()
		if unopened {
			retry.wait(admission, err)
		} else {
			failing.Stop()
			place.wait(admission)
			failing.Reset(agentStartRetries)
		}
	}
}

func (s *Service) runRemoteAgent(relay *agentRelay, caller contract.Principal, turn contract.AgentTurn, target runtimeTarget) contract.AgentEndedRequest {
	ctx := relay.ctx
	defer s.reapWorkers()
	link, cancel := context.WithCancel(ctx)
	defer cancel()
	defer relay.stopRetries()
	s.relays.mu.Lock()
	select {
	case answer := <-relay.ended:
		s.relays.mu.Unlock()
		return answer
	default:
	}
	if relay.retries.Err() == nil {
		// An unacknowledged start goes only to its original worker. It
		// deduplicates by ID before opening a session. After agent.started
		// the worker is already running and wants only controls.
		if !relay.started {
			relay.messages <- contract.BoxMessage{Body: turn}
		}
		relay.ready = true
	}
	s.relays.mu.Unlock()
	result := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true, Error: "the agent's provider stream is unavailable"}
	if target.serve != nil {
		s.wakeAgentReady(caller.Session)
		duration := time.Duration(turn.TimeoutMS) * time.Millisecond
		var refused *contract.AgentEndedRequest
		go func() {
			defer close(relay.gone)
			refused = s.serveAgentLink(link, relay, target, duration)
		}()
		var timeout <-chan time.Time
		if duration > 0 {
			timer := time.NewTimer(duration + 10*time.Second)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case answer := <-relay.ended:
			relay.stopRetries()
			// The worker closes its channel after the terminal acknowledgement.
			// Closing our link first would race its receipt of that acknowledgement.
			select {
			case <-relay.gone:
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			cancel()
			<-relay.gone
			return answer
		case <-ctx.Done():
			result.Outcome = contract.TurnStopped
		case <-timeout:
			result.Error = "the agent's provider did not settle"
		case <-relay.gone:
			result.Error = "the agent's provider disconnected; its result is unknown"
		}
		relay.stopRetries()
		cancel()
		<-relay.gone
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
	// Shutdown cuts the host socket before cancelling the link context.
	// Neither event is a worker failure. Leave the attempt for the next
	// engine, including a queued launch the drain refused.
	if s.runtime.ctx != nil && s.runtime.ctx.Err() != nil || s.runtime.links != nil && s.runtime.links.Err() != nil {
		return contract.AgentEndedRequest{}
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
