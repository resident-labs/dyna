package engine

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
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

// One relay lives for exactly one waiting dispatch. The compute process keeps
// the workflow, name and slots. Only the agent's bound provider sees its prompt.
type agentRelay struct {
	session  contract.SessionID
	messages chan contract.BoxMessage
	ended    chan contract.AgentEndedRequest
	done     chan struct{}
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

func (s *Service) AgentControl(ctx context.Context, caller contract.Principal, req contract.AgentControlRequest) (contract.AgentControlResponse, *contract.Error) {
	var out contract.AgentControlResponse
	relay := s.relays.relay(req.ID)
	if caller.Kind != contract.PrincipalSession || relay == nil || relay.session != caller.Session {
		return out, forbidden()
	}
	var body contract.BoxMessageBody = contract.Workflow2Steer{Text: req.Text}
	if req.Stop {
		body = contract.AgentStop{ID: req.ID}
	}
	select {
	case relay.messages <- contract.BoxMessage{Body: body}:
		return out, nil
	case <-ctx.Done():
		return out, failure(ctx.Err())
	case <-relay.done:
		return out, &contract.Error{Code: contract.ErrConflict, Message: "agent turn ended"}
	}
}

func (s *Service) runRemoteAgent(ctx context.Context, caller contract.Principal, turn contract.AgentTurn, target runtimeTarget) contract.AgentEndedRequest {
	relay := &agentRelay{session: caller.Session, messages: make(chan contract.BoxMessage, 1), ended: make(chan contract.AgentEndedRequest, 1), done: make(chan struct{})}
	relay.messages <- contract.BoxMessage{Body: turn}
	s.relays.mu.Lock()
	if s.relays.remote == nil {
		s.relays.remote = make(map[contract.AgentID]*agentRelay)
	}
	s.relays.remote[turn.ID] = relay
	s.relays.mu.Unlock()
	defer func() {
		s.relays.mu.Lock()
		delete(s.relays.remote, turn.ID)
		close(relay.done)
		s.relays.mu.Unlock()
		s.reapWorkers()
	}()
	result := contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true, Error: "the agent's provider stream is unavailable"}
	if target.serve != nil && s.sendAgent(caller.Session, contract.AgentReady{ID: turn.ID}) {
		link, cancel := context.WithCancel(ctx)
		// Reattach to the same claim and consume the same channel. Neither a
		// prompt nor a control already taken from it can safely be repeated.
		retries, stopRetries := context.WithCancel(link)
		defer stopRetries()
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			var retry runtimeLinkRetry
			for {
				err := target.serve(link, relay.messages)
				if !retry.wait(retries, err) {
					return
				}
			}
		}()
		var timeout <-chan time.Time
		if turn.TimeoutMS > 0 {
			timer := time.NewTimer(time.Duration(turn.TimeoutMS)*time.Millisecond + 10*time.Second)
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
		// A completed report racing stream teardown is still authoritative.
		select {
		case answer := <-relay.ended:
			return answer
		default:
		}
	}
	// Never replay on an ambiguous disconnect. Deleting this exact binding
	// obliges the runtime host to retire it before the next agent can start.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), computeLost+5*time.Second)
	defer cancel()
	if _, problem := s.AgentEnded(settle, caller, result); problem != nil {
		result.Outcome = contract.TurnFailed
		result.Error = "the agent could not settle; its result is unknown: " + problem.Message
	}
	return result
}
