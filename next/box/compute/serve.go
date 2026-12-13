package compute

import (
	"context"
	"log"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// keptResults bounds the delivered results a server holds to answer a call sent again: a harness sends one again only when its
// answer was lost on the way, within seconds. A call whose result was let go is not run again: it is answered with Forgotten.
const keptResults = 64

// Forgotten answers a call sent again after its result was let go.
const Forgotten = "this call already ran in this box, and its result is no longer held: check what it did before doing it again"

// Replaced is the refusal of a call meant for another compute process: the box restarted or was replaced since.
const Replaced = "compute was replaced: this call did not run in the current box, and whether it ran in the old one is unknown"

// Server answers the compute calls the engine sends this box for model harnesses that run elsewhere. Its box is the one
// compute process its Workspace names; a call for any other is refused, so nothing meant for a replaced box runs here.
type Server struct {
	Executor  *Executor
	Workspace string
	Dir       string // the session's checkout, where a call with no folder of its own runs
	AgentDir  string // PiG's agent folder, whose AGENTS.md and skills a session's prompt shows
	// Attach stores an input's files in the box, where the tools read them.
	Attach func(context.Context, contract.TurnInput) (contract.TurnInput, error)
	// Answer sends one answer to the engine, waiting out an engine restart. One it refuses is answered with its refusal.
	Answer func(context.Context, contract.ComputeAnswerRequest) error

	mu sync.Mutex
	// turns holds each recent turn's executions: its tool calls by call ID, and each other call by its ID until its answer
	// returns. A turn's Jobs call joins them all.
	turns map[contract.TurnID]map[string]*execution
	order []contract.TurnID // the turns, oldest first, at most keptTurns
	held  []*execution      // the tool calls whose answers the engine took, oldest first
}

// execution is one call the box runs or answers. Its one completion signal, ended, closes only once its answers returned.
type execution struct {
	cancel  context.CancelFunc // a tool call's, which stops waiting for it
	ended   chan struct{}
	answers []string // the IDs waiting for a tool call's result
	done    bool     // the tool call ended; its result is nil once let go
	result  *contract.ToolResult
}

// calls is the turn's executions, made when the turn is new. The caller holds mu.
func (s *Server) calls(turn contract.TurnID) map[string]*execution {
	if s.turns == nil {
		s.turns = map[contract.TurnID]map[string]*execution{}
	}
	calls, ok := s.turns[turn]
	if !ok {
		calls = map[string]*execution{}
		s.turns[turn] = calls
		if s.order = append(s.order, turn); len(s.order) > keptTurns {
			delete(s.turns, s.order[0])
			s.order = s.order[1:]
		}
	}
	return calls
}

// Handle starts on one call and returns; ctx is the box's, which ends what still runs. Each call but a tool call is answered
// once, as an execution of its turn that ends when its answer returns.
func (s *Server) Handle(ctx context.Context, call contract.ComputeCall) {
	answer := contract.ComputeAnswerRequest{ID: call.ID, Workspace: s.Workspace}
	if call.Workspace != s.Workspace {
		answer.Error = &contract.Error{Code: contract.ErrStale, Message: Replaced}
		go s.answer(ctx, answer)
		return
	}
	scope := call.Scope
	if scope.Dir == "" {
		scope.Dir = s.Dir
	}
	if call.Tool != nil {
		s.tool(ctx, call.ID, scope, *call.Tool)
		return
	}
	s.mu.Lock()
	calls := s.calls(call.Turn)
	var prior []*execution
	switch {
	case call.Cancel != "":
		if e, ok := calls[call.Cancel]; ok && !e.done {
			e.cancel()
		}
	case call.Jobs:
		// The turn ends here: its tool calls still running stop waiting, as a stopped turn's do, and the answer follows
		// every answer the turn's calls have on their way, a Jobs call's sent before it included.
		for _, e := range calls {
			if e.cancel != nil && !e.done {
				e.cancel()
			}
			prior = append(prior, e)
		}
	}
	e := &execution{ended: make(chan struct{})}
	calls[call.ID] = e
	s.mu.Unlock()
	if call.StepAside != nil {
		s.Executor.shell.StepAside(*call.StepAside)
	}
	go func() {
		defer s.ended(call.Turn, call.ID, e)
		switch {
		case call.Cancel != "", call.StepAside != nil:
		case call.Files != nil:
			files, err := ReadFiles(ctx, call.Turn, call.Files)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
			}
			answer.Files = files
		case call.Attach != nil:
			input, err := s.Attach(ctx, *call.Attach)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Attach = &input
		case call.Jobs:
			for _, e := range prior {
				select {
				case <-e.ended:
				case <-ctx.Done():
					return
				}
			}
			answer.Jobs, answer.HostJobs = s.Executor.shell.Running()
		case call.Context:
			sections, err := promptContext(ctx, s.AgentDir, scope.Dir)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Context = sections
		default:
			answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names one of tool, cancel, stepAside, files, attach, jobs and context"}
		}
		s.answer(ctx, answer)
	}()
}

// ended closes an answered execution's signal and lets it go: a later Jobs call has nothing of it to wait for.
func (s *Server) ended(turn contract.TurnID, id string, e *execution) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turns[turn][id] == e {
		delete(s.turns[turn], id)
	}
	close(e.ended)
}

// tool runs a turn's call once. A call sent again while it runs waits for the same result, one sent after it ended gets the
// result it had, and one sent after that result was let go is refused rather than run again.
func (s *Server) tool(ctx context.Context, id string, scope contract.ToolScope, req contract.ToolRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls(req.Turn)
	if e, ok := calls[req.Call]; ok {
		if !e.done {
			e.answers = append(e.answers, id)
			return
		}
		// Its answer again, as an execution of its own the turn's Jobs call waits for.
		answer := contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: e.result}
		if e.result == nil {
			answer.Error = &contract.Error{Code: contract.ErrConflict, Message: Forgotten}
		}
		again := &execution{ended: make(chan struct{})}
		calls[id] = again
		go func() {
			defer s.ended(req.Turn, id, again)
			s.answer(ctx, answer)
		}()
		return
	}
	run, cancel := context.WithCancel(ctx)
	e := &execution{cancel: cancel, ended: make(chan struct{}), answers: []string{id}}
	calls[req.Call] = e
	go func() {
		defer cancel()
		result := s.Executor.Call(run, scope, req)
		s.mu.Lock()
		e.done, e.result = true, &result
		answers := e.answers
		e.answers = nil
		s.mu.Unlock()
		delivered := true
		for _, id := range answers {
			delivered = s.answer(ctx, contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: &result}) && delivered
		}
		close(e.ended)
		if !delivered {
			return // held until its turn is forgotten, for a harness that asks again
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.held = append(s.held, e); len(s.held) > keptResults {
			s.held[0].result = nil
			s.held = s.held[1:]
		}
	}()
}

// answer sends one answer and reports whether the engine took it. An answer the engine cannot take, such as one too large, is
// answered with why, so nothing waits on it.
func (s *Server) answer(ctx context.Context, answer contract.ComputeAnswerRequest) bool {
	err := s.Answer(ctx, answer)
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	log.Printf("compute answer %s: %v", answer.ID, err)
	refused := contract.ComputeAnswerRequest{ID: answer.ID, Workspace: answer.Workspace, Error: &contract.Error{Code: contract.ErrUnavailable, Message: "the box could not send its answer: " + err.Error()}}
	if err := s.Answer(ctx, refused); err != nil {
		log.Printf("compute answer %s: %v", answer.ID, err)
	}
	return false
}
