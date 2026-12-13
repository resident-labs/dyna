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

	mu    sync.Mutex
	turns map[contract.TurnID]map[string]*started // each recent turn's calls, by call ID
	order []contract.TurnID                       // the turns, oldest first, at most keptTurns
	held  []*started                              // the finished calls whose answers the engine took, oldest first
}

type started struct {
	cancel  context.CancelFunc
	ended   chan struct{} // closes once the call ended and its answers went
	answers []string      // the IDs waiting for the result
	done    bool          // the call ended; its result is nil once let go
	result  *contract.ToolResult
}

// Handle starts on one call and returns; ctx is the box's, which ends what still runs.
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
	switch {
	case call.Tool != nil:
		s.tool(ctx, call.ID, scope, *call.Tool)
	case call.Cancel != "":
		s.mu.Lock()
		if c, ok := s.turns[call.Turn][call.Cancel]; ok && !c.done {
			c.cancel()
		}
		s.mu.Unlock()
		go s.answer(ctx, answer)
	case call.StepAside != nil:
		s.Executor.shell.StepAside(*call.StepAside)
		go s.answer(ctx, answer)
	case call.Files != nil:
		go func() {
			files, err := ReadFiles(ctx, call.Turn, call.Files)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
			}
			answer.Files = files
			s.answer(ctx, answer)
		}()
	case call.Attach != nil:
		go func() {
			input, err := s.Attach(ctx, *call.Attach)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Attach = &input
			s.answer(ctx, answer)
		}()
	case call.Jobs:
		// The turn ends here: its calls still running stop waiting, as a stopped turn's do, and the answer follows theirs.
		s.mu.Lock()
		var running []*started
		for _, c := range s.turns[call.Turn] {
			if !c.done {
				c.cancel()
				running = append(running, c)
			}
		}
		s.mu.Unlock()
		go func() {
			for _, c := range running {
				select {
				case <-c.ended:
				case <-ctx.Done():
					return
				}
			}
			answer.Jobs, answer.HostJobs = s.Executor.shell.Running()
			s.answer(ctx, answer)
		}()
	case call.Context:
		go func() {
			sections, err := promptContext(ctx, s.AgentDir, scope.Dir)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Context = sections
			s.answer(ctx, answer)
		}()
	default:
		answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names one of tool, cancel, stepAside, files, attach, jobs and context"}
		go s.answer(ctx, answer)
	}
}

// tool runs a turn's call once. A call sent again while it runs waits for the same result, one sent after it ended gets the
// result it had, and one sent after that result was let go is refused rather than run again.
func (s *Server) tool(ctx context.Context, id string, scope contract.ToolScope, req contract.ToolRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turns == nil {
		s.turns = map[contract.TurnID]map[string]*started{}
	}
	calls, ok := s.turns[req.Turn]
	if !ok {
		calls = map[string]*started{}
		s.turns[req.Turn] = calls
		if s.order = append(s.order, req.Turn); len(s.order) > keptTurns {
			delete(s.turns, s.order[0])
			s.order = s.order[1:]
		}
	}
	if c, ok := calls[req.Call]; ok {
		answer := contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: c.result}
		switch {
		case !c.done:
			c.answers = append(c.answers, id)
			return
		case c.result == nil:
			answer.Error = &contract.Error{Code: contract.ErrConflict, Message: Forgotten}
		}
		go s.answer(ctx, answer)
		return
	}
	run, cancel := context.WithCancel(ctx)
	c := &started{cancel: cancel, ended: make(chan struct{}), answers: []string{id}}
	calls[req.Call] = c
	go func() {
		defer cancel()
		result := s.Executor.Call(run, scope, req)
		s.mu.Lock()
		c.done, c.result = true, &result
		answers := c.answers
		c.answers = nil
		s.mu.Unlock()
		delivered := true
		for _, id := range answers {
			delivered = s.answer(ctx, contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: &result}) && delivered
		}
		close(c.ended) // after its answers, which the turn's jobs follow
		if !delivered {
			return // held until its turn is forgotten, for a harness that asks again
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.held = append(s.held, c); len(s.held) > keptResults {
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
