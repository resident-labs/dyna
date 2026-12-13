package compute

import (
	"context"
	"log"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// keptResults bounds the finished tool calls a server remembers to answer again. A call is sent again only across an
// engine restart or a reconnect, within seconds of its first answer.
const keptResults = 64

// Replaced is the refusal of a call meant for another compute process: the box restarted or was replaced since.
const Replaced = "compute was replaced: this call did not run in the current box, and whether it ran in the old one is unknown"

// Server answers the compute calls the engine sends this box for model harnesses that run elsewhere. Its box is the one
// compute process its Workspace names; a call for any other is refused, so nothing meant for a replaced box runs here.
type Server struct {
	Executor  *Executor
	Workspace string
	Dir       string // the session's checkout, where a call with no folder of its own runs
	// Attach stores an input's files in the box, where the tools read them.
	Attach func(context.Context, contract.TurnInput) (contract.TurnInput, error)
	// Answer sends one answer to the engine, waiting out an engine restart. One it refuses is answered with its refusal.
	Answer func(context.Context, contract.ComputeAnswerRequest) error

	mu       sync.Mutex
	calls    map[toolCall]*started
	finished []toolCall // the finished calls, oldest first
}

// toolCall is what a box runs once: a turn's call.
type toolCall struct {
	turn contract.TurnID
	call string
}

type started struct {
	cancel  context.CancelFunc
	answers []string // the IDs waiting for the result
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
		if c, ok := s.calls[toolCall{call.Turn, call.Cancel}]; ok && c.result == nil {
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
		answer.Jobs, answer.HostJobs = s.Executor.shell.Running()
		go s.answer(ctx, answer)
	default:
		answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names one of tool, cancel, stepAside, files, attach and jobs"}
		go s.answer(ctx, answer)
	}
}

// tool runs a turn's call once. A call sent again while it runs waits for the same result, and one sent after it ended gets
// the result it had.
func (s *Server) tool(ctx context.Context, id string, scope contract.ToolScope, req contract.ToolRequest) {
	key := toolCall{req.Turn, req.Call}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[toolCall]*started{}
	}
	if c, ok := s.calls[key]; ok {
		if c.result != nil {
			go s.answer(ctx, contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: c.result})
			return
		}
		c.answers = append(c.answers, id)
		return
	}
	run, cancel := context.WithCancel(ctx)
	c := &started{cancel: cancel, answers: []string{id}}
	s.calls[key] = c
	go func() {
		defer cancel()
		result := s.Executor.Call(run, scope, req)
		s.mu.Lock()
		c.result = &result
		answers := c.answers
		s.finished = append(s.finished, key)
		if len(s.finished) > keptResults {
			delete(s.calls, s.finished[0])
			s.finished = s.finished[1:]
		}
		s.mu.Unlock()
		for _, id := range answers {
			s.answer(ctx, contract.ComputeAnswerRequest{ID: id, Workspace: s.Workspace, Tool: &result})
		}
	}()
}

// answer sends one answer. An answer the engine cannot take, such as one too large, is answered with why, so nothing waits on it.
func (s *Server) answer(ctx context.Context, answer contract.ComputeAnswerRequest) {
	err := s.Answer(ctx, answer)
	if err == nil || ctx.Err() != nil {
		return
	}
	log.Printf("compute answer %s: %v", answer.ID, err)
	refused := contract.ComputeAnswerRequest{ID: answer.ID, Workspace: answer.Workspace, Error: &contract.Error{Code: contract.ErrUnavailable, Message: "the box could not send its answer: " + err.Error()}}
	if err := s.Answer(ctx, refused); err != nil {
		log.Printf("compute answer %s: %v", answer.ID, err)
	}
}
