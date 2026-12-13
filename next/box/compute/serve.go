package compute

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"

	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/contract"
)

// keptEnded bounds the ended turns a server remembers, whose requests delivered again are still fenced. A turn is let go only
// once its end was joined and answered; an active one never is.
const keptEnded = 64

// keptResultBytes bounds the delivered tool results a server holds for a request naming a call again, across every turn.
// Past it the oldest is let go, and a request naming its call is answered with Forgotten: never run again.
const keptResultBytes = 32 << 20

// Forgotten answers a request naming a call whose delivered result was let go.
const Forgotten = "this call already ran in this box, and its result is no longer held: check what it did before doing it again"

// Replaced is the refusal of a call meant for another compute process: the box restarted or was replaced since.
const Replaced = "compute was replaced: this call did not run in the current box, and whether it ran in the old one is unknown"

// Sealed is the refusal of a call that came after its turn's end in compute.
const Sealed = "the turn already ended in compute; no new operation started"

// Server answers the compute calls the engine sends this box for model harnesses that run elsewhere. Its box is the one
// compute process its Workspace names; a call for any other is refused, so nothing meant for a replaced box runs here.
type Server struct {
	Executor  *Executor
	Workspace string
	Dir       string // the session's checkout, where a call with no folder of its own runs
	AgentDir  string // PiG's agent folder, whose AGENTS.md and skills a session's prompt shows
	// Attach stores an input's files in the box, where the tools read them.
	Attach func(context.Context, contract.TurnInput) (contract.TurnInput, error)
	// Post sends a workflow agent's post to its parent, its paths read from dir.
	Post func(ctx context.Context, agent contract.AgentID, dir, text string, paths []string) error
	// Dyna runs a session's own call of a Dyna tool in the box's Dyna server, as an in-box harness's call does.
	Dyna func(ctx context.Context, name string, args map[string]json.RawMessage) mcphttp.Result
	// Answer sends one answer to the engine, waiting out an engine restart. One it refuses is answered with its refusal.
	Answer func(context.Context, contract.ComputeAnswerRequest) error
	// MCP holds the room MCP servers this box installed, by name, which MCP calls reach.
	MCP map[string]MCPServer

	mu        sync.Mutex
	turns     map[contract.TurnID]*turn
	ended     []contract.TurnID // the turns whose end was joined and answered, oldest first: only these are let go
	held      []*toolRun        // the delivered tool results held, oldest first
	heldBytes int
	upstreams map[string]*upstream
}

// turn is what a server keeps of one turn: the engine's requests and the harness's tool calls, two identities kept apart.
type turn struct {
	sealed bool // a Jobs request came: no later work begins
	// requests holds every request delivered, by the engine's ID: open while its answer is on its way, closed once it
	// returned. One delivered again is never run again.
	requests map[string]chan struct{}
	// tools holds the tool calls run, by the harness's call ID: each request naming one joins it.
	tools map[string]*toolRun
	// mcp stops the turn's MCP calls from waiting on their servers.
	mcp []context.CancelFunc
}

type toolRun struct {
	cancel  context.CancelFunc
	ended   chan struct{}        // closes once the tool returned, with result set
	result  *contract.ToolResult // nil once let go
	size    int                  // the result's encoded size
	waiting int                  // the requests that need its result and have not sent it
	kept    bool                 // in the server's held results
}

// Handle starts on one request and returns; ctx is the box's, which ends what still runs. Each request is answered once: a
// request delivered again joins or follows its first delivery.
func (s *Server) Handle(ctx context.Context, call contract.ComputeCall) {
	answer := contract.ComputeAnswerRequest{ID: call.ID, Workspace: s.Workspace}
	if call.Workspace != s.Workspace {
		answer.Error = &contract.Error{Code: contract.ErrStale, Message: Replaced}
		go s.answer(ctx, answer)
		return
	}
	// An MCP call outside a turn only starts a server's session or lists its tools, which change nothing: it is answered
	// with no record kept, and a delivery again runs again.
	if call.MCP != nil && call.Turn == "" {
		go func() {
			callCtx, cancel := context.WithTimeout(ctx, mcpWait)
			defer cancel()
			answer.MCP, answer.Error = s.mcp(callCtx, ctx, *call.MCP)
			s.answer(ctx, answer)
		}()
		return
	}
	scope := call.Scope
	if scope.Dir == "" {
		scope.Dir = s.Dir
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turns == nil {
		s.turns = map[contract.TurnID]*turn{}
	}
	t := s.turns[call.Turn]
	if t == nil {
		t = &turn{requests: map[string]chan struct{}{}, tools: map[string]*toolRun{}}
		s.turns[call.Turn] = t
	}
	if _, ok := t.requests[call.ID]; ok {
		return
	}
	answered := make(chan struct{})
	t.requests[call.ID] = answered
	// work makes the answer outside the lock and reports whether to send it: not once the box is going. sent runs once
	// the answer returned.
	work, sent := func() bool { return true }, func() {}
	switch {
	case t.sealed && !call.Jobs:
		answer.Error = &contract.Error{Code: contract.ErrStale, Message: Sealed}
	case call.Tool != nil:
		run := t.tools[call.Tool.Call]
		if run == nil {
			runCtx, cancel := context.WithCancel(ctx)
			run = &toolRun{cancel: cancel, ended: make(chan struct{})}
			t.tools[call.Tool.Call] = run
			go func() {
				defer cancel()
				var result contract.ToolResult
				name, dyna := strings.CutPrefix(call.Tool.Tool, "mcp__dyna__")
				switch {
				case call.Tool.Tool == "post" && scope.Agent != "":
					result = s.post(runCtx, scope, *call.Tool)
				case dyna && scope.Tools == nil: // the session's own conversation; an agent's grant names no Dyna tool
					result = s.dyna(runCtx, name, *call.Tool)
				default:
					result = s.Executor.Call(runCtx, scope, *call.Tool)
				}
				data, _ := json.Marshal(result)
				s.mu.Lock()
				run.result, run.size = &result, len(data)
				close(run.ended)
				s.mu.Unlock()
			}()
		}
		run.waiting++
		work = func() bool {
			select {
			case <-run.ended:
			case <-ctx.Done():
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if answer.Tool = run.result; run.result == nil {
				answer.Error = &contract.Error{Code: contract.ErrConflict, Message: Forgotten}
			}
			return true
		}
		sent = func() { s.delivered(run) }
	case call.Cancel != "":
		if run := t.tools[call.Cancel]; run != nil {
			run.cancel()
		}
	case call.StepAside != nil:
		s.Executor.shell.StepAside(*call.StepAside)
	case call.Files != nil:
		work = func() bool {
			files, err := ReadFiles(ctx, call.Turn, call.Files)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
			}
			answer.Files = files
			return true
		}
	case call.Attach != nil:
		work = func() bool {
			input, err := s.Attach(ctx, *call.Attach)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Attach = &input
			return true
		}
	case call.MCP != nil:
		callCtx, stop := context.WithCancel(ctx)
		t.mcp = append(t.mcp, stop)
		work = func() bool {
			defer stop()
			answer.MCP, answer.Error = s.mcp(callCtx, ctx, *call.MCP)
			return ctx.Err() == nil
		}
	case call.Context:
		work = func() bool {
			sections, err := promptContext(ctx, s.AgentDir, scope.Dir)
			if err != nil {
				answer.Error = &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
			answer.Context = sections
			return true
		}
	case call.Jobs:
		// The turn ends here: no later work begins, its tools still running stop waiting, as a stopped turn's do, and the
		// answer follows every answer of the turn on its way, an earlier Jobs request's included.
		t.sealed = true
		for _, run := range t.tools {
			run.cancel()
		}
		for _, stop := range t.mcp {
			stop()
		}
		var prior []chan struct{}
		for id, other := range t.requests {
			if id != call.ID {
				prior = append(prior, other)
			}
		}
		work = func() bool {
			for _, other := range prior {
				select {
				case <-other:
				case <-ctx.Done():
					return false
				}
			}
			answer.Jobs, answer.HostJobs = s.Executor.shell.Running()
			return true
		}
		sent = func() { s.end(call.Turn, t) }
	default:
		answer.Error = &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names one of tool, cancel, stepAside, files, attach, jobs, context and mcp"}
	}
	go func() {
		defer close(answered)
		if work() {
			s.answer(ctx, answer)
			sent()
		}
	}()
}

// post sends an agent's post, as its in-box post tool does.
func (s *Server) post(ctx context.Context, scope contract.ToolScope, req contract.ToolRequest) contract.ToolResult {
	var input struct {
		Text  string   `json:"text"`
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(req.Args, &input); err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	if input.Text == "" && len(input.Paths) == 0 {
		return contract.ToolResult{Error: "give text or paths"}
	}
	if err := s.Post(ctx, scope.Agent, scope.Dir, input.Text, input.Paths); err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "Posted."}}}
}

// dyna runs a session's call of a Dyna tool, linked to the model's call it runs under.
func (s *Server) dyna(ctx context.Context, name string, req contract.ToolRequest) contract.ToolResult {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(req.Args, &args); err != nil || args == nil {
		return contract.ToolResult{Error: "the arguments of a Dyna tool are an object"}
	}
	delete(args, contract.ToolCallIDArgument)
	if req.Root != "" {
		args[contract.ToolCallIDArgument], _ = json.Marshal(req.Root)
	}
	out := s.Dyna(ctx, name, args)
	result := contract.ToolResult{IsError: out.IsError, Structured: out.StructuredContent}
	for _, block := range out.Content {
		result.Content = append(result.Content, contract.ToolContent(block))
	}
	return result
}

// delivered notes a tool result sent: once no request needs it, it is held for one naming the call again, within
// keptResultBytes across every turn. One larger than that alone is let go at once.
func (s *Server) delivered(run *toolRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run.waiting--; run.waiting > 0 || run.result == nil || run.kept {
		return
	}
	run.kept = true
	s.held, s.heldBytes = append(s.held, run), s.heldBytes+run.size
	for s.heldBytes > keptResultBytes {
		oldest := s.held[0]
		s.held, s.heldBytes = s.held[1:], s.heldBytes-oldest.size
		oldest.kept = false
		// A request that joined it reads it still, and holds it again once sent.
		if oldest.waiting == 0 {
			oldest.result = nil
		}
	}
}

// end notes a turn's end joined and answered: the turn can be let go, the oldest such past keptEnded.
func (s *Server) end(id contract.TurnID, t *turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turns[id] != t {
		return
	}
	for _, ended := range s.ended {
		if ended == id {
			return
		}
	}
	if s.ended = append(s.ended, id); len(s.ended) > keptEnded {
		delete(s.turns, s.ended[0])
		s.ended = s.ended[1:]
	}
}

// answer sends one answer. An answer the engine cannot take, such as one too large, is answered with why, so nothing waits
// on it.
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
