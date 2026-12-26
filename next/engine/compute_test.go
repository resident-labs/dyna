package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// computeBox answers the compute calls of a session's box channel as the box agent does, in a folder of its own.
type computeBox struct {
	server *compute.Server
	dir    string
	calls  chan contract.ComputeCall // every compute call the box received
}

func newComputeBox(t *testing.T, s *Service, session contract.SessionID, workspace string) *computeBox {
	t.Helper()
	jobs := shell.New(shell.Config{After: time.After, Report: func(contract.ShellJobEndedRequest) error { return nil }})
	t.Cleanup(jobs.Close)
	b := &computeBox{dir: t.TempDir(), calls: make(chan contract.ComputeCall, 256)}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	b.server = &compute.Server{Executor: compute.New(jobs), Workspace: workspace, Dir: b.dir, Answer: func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
		if _, problem := s.ComputeAnswer(ctx, caller, answer); problem != nil {
			return errors.New(problem.Message)
		}
		return nil
	}}
	return b
}

// serve answers the compute calls of messages until it closes.
func (b *computeBox) serve(ctx context.Context, messages <-chan contract.BoxMessage) {
	go func() {
		for message := range messages {
			if call, ok := message.Body.(contract.ComputeCall); ok {
				b.calls <- call
				b.server.Handle(ctx, call)
			}
		}
	}()
}

// conversation is a runtime conversation of the session bound to workspace.
func conversation(session contract.SessionID, workspace string) private.Conversation {
	return private.Conversation{Session: session, Workspace: workspace}
}

// tool runs one call through the engine as a runtime conversation's route does.
func tool(ctx context.Context, s *Service, c private.Conversation, req contract.ToolRequest) (contract.ToolResult, *contract.Error) {
	answer, problem := s.Compute(ctx, c, contract.ComputeCall{Turn: req.Turn, Tool: &req})
	if problem != nil {
		return contract.ToolResult{}, problem
	}
	return *answer.Tool, nil
}

func toolRequest(turn contract.TurnID, call, tool string, args any) contract.ToolRequest {
	raw, _ := json.Marshal(args)
	return contract.ToolRequest{Turn: turn, Call: call, Root: call, Tool: tool, Args: raw}
}

// A harness outside the box calls its workspace tools through the engine: the box runs each in the session's checkout and
// the harness gets its result.
func TestARemoteHarnessRunsToolsInTheBox(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	c := conversation(session, "w1")
	if result, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "notes.txt", "content": "from afar\n"})); problem != nil || result.IsError {
		t.Fatalf("write: %+v %v", result, problem)
	}
	result, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_2", "bash", map[string]string{"command": "cat notes.txt; pwd"}))
	if problem != nil || !strings.Contains(result.Content[0].Text, "from afar") || !strings.Contains(result.Content[0].Text, box.dir) {
		t.Fatalf("bash: %+v %v", result, problem)
	}
	notes := filepath.Join(box.dir, "notes.txt")
	files, problem := s.Compute(ctx, c, contract.ComputeCall{Turn: "turn_a", Files: []string{notes}})
	if problem != nil || len(files.Files) != 1 || string(files.Files[notes]) != "from afar\n" {
		t.Fatalf("files %+v, %v", files.Files, problem)
	}
	// An agent's conversation reaches compute only through a dispatched agent bound to a serving activation; this one has neither,
	// so the engine refuses it before anything goes to the box.
	agent := c
	agent.Agent = "unbound"
	if _, problem := tool(ctx, s, agent, toolRequest("turn_a", "toolu_3", "write", map[string]string{"path": "agent.txt", "content": "x"})); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("agent call: %v", problem)
	}
	if _, err := os.Stat(filepath.Join(box.dir, "agent.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused agent call reached the box: %v", err)
	}
	jobs, hostJobs, err := s.computeJobs(ctx, session, "w1", "turn_a")
	if err != nil || len(jobs) != 0 || len(hostJobs) != 0 {
		t.Fatalf("jobs %v %v, %v", jobs, hostJobs, err)
	}
	if n := s.computePending(session); n != 0 {
		t.Fatalf("%d calls pending", n)
	}
}

// A call made while the box is away goes out when it connects again, and runs once however often it was sent.
func TestACallWaitsForTheBoxAndRunsOnce(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	done := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo ran >> count.txt"}))
		done <- problem
	}()
	waitFor(t, func() bool { return s.computePending(session) == 1 })
	first, cancel := context.WithCancel(ctx)
	messages, problem := testChannel(t, s, first, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	// The first channel takes the call and drops before the box answers; the next one sends it again.
	select {
	case message := <-messages:
		for {
			if _, ok := message.Body.(contract.ComputeCall); ok {
				break
			}
			message = <-messages
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not go out")
	}
	cancel()
	for range messages {
	}
	second, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, second)
	select {
	case problem := <-done:
		if problem != nil {
			t.Fatal(problem)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no result after the box came back")
	}
	if data, _ := os.ReadFile(filepath.Join(box.dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}

// A box of another workspace refuses a call: it did not run in the current box, and the harness hears so.
func TestACallForAReplacedBoxIsRefused(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w2")
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	if _, problem := tool(ctx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "stale.txt", "content": "x"})); problem == nil || problem.Code != contract.ErrStale || problem.Message != compute.Replaced {
		t.Fatalf("refusal %v", problem)
	}
	if _, err := os.Stat(filepath.Join(box.dir, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("a replaced box's call ran: %v", err)
	}
}

// A lost worker connection cancels the engine's handler, not the tool in
// the box. A reset of just the request is a real cancellation.
func TestComputeWorkerDisconnect(t *testing.T) {
	for _, mode := range []string{"engine closes link", "worker closes link", "worker cancels request"} {
		t.Run(mode, func(t *testing.T) {
			s, _, session, ctx := setup(t)
			caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
			box := newComputeBox(t, s, session, "w1")
			messages, problem := testChannel(t, s, ctx, caller)
			if problem != nil {
				t.Fatal(problem)
			}
			started, finish := make(chan struct{}), make(chan struct{})
			box.server.Executor.Script = func(run context.Context, _ contract.ToolScope, _ contract.ToolRequest) contract.ToolResult {
				close(started)
				select {
				case <-run.Done():
					return contract.ToolResult{Error: "aborted"}
				case <-finish:
					return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "finished"}}}
				}
			}
			box.serve(ctx, messages)
			req := toolRequest("turn_a", "once", contract.ExecTool, map[string]string{"code": "work"})
			c := conversation(session, "w1")
			server, peer := net.Pipe()
			defer server.Close()
			retired := make(chan struct{})
			go provider.ServeLink(ctx, server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(retired)
				tool(r.Context(), s, c, req)
			}))
			link, err := provider.ClientLink(ctx, peer)
			if err != nil {
				t.Fatal(err)
			}
			defer link.Close()
			requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			request, err := http.NewRequestWithContext(requestCtx, "POST", "http://dyna/v1/tool.call", nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				if resp, err := link.RoundTrip(request); err == nil {
					resp.Body.Close()
				}
			}()
			select {
			case <-started:
			case <-requestCtx.Done():
				t.Fatal("tool did not start")
			}
			switch mode {
			case "engine closes link":
				server.Close()
			case "worker closes link":
				link.Close()
			default:
				cancel()
			}
			select {
			case <-retired:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not retire")
			}
			<-box.calls // original request
			if mode == "worker cancels request" {
				select {
				case next := <-box.calls:
					if next.Cancel != req.Call {
						t.Fatalf("missing cancel: %+v", next)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("worker stop did not cancel the call")
				}
			} else {
				if n := s.computePending(session); n != 0 {
					t.Fatalf("disconnect queued %d requests, want no cancel", n)
				}
				close(finish)
			}
			// The same identity must yield the original result, not run again.
			retry, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			got, p := tool(retry, s, c, req)
			if p != nil {
				t.Fatal(p)
			}
			if mode == "worker cancels request" {
				if got.Error != "aborted" {
					t.Fatalf("user stop: %+v", got)
				}
			} else if len(got.Content) != 1 || got.Content[0].Text != "finished" {
				t.Fatalf("lost result: %+v", got)
			}
		})
	}
}

// A harness that gives up on a call has the box stop waiting for it: the command goes on as a job.
func TestAnAbandonedCallIsCancelledInTheBox(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	// The command says it started through a fifo, whose read waits for it: a call cancelled before it starts never runs.
	started := filepath.Join(box.dir, "started")
	if err := syscall.Mkfifo(started, 0o600); err != nil {
		t.Fatal(err)
	}
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(callCtx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo go > started; sleep 30"}))
		done <- problem
	}()
	<-box.calls
	if _, err := os.ReadFile(started); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	select {
	case call := <-box.calls:
		if call.Cancel != "toolu_1" || call.Turn != "turn_a" || call.Workspace != "w1" {
			t.Fatalf("cancel %+v", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the box was not told to stop waiting")
	}
	waitFor(t, func() bool {
		jobs, _, err := s.computeJobs(ctx, session, "w1", "turn_a")
		return err == nil && len(jobs) == 1
	})
}

// dropFirstCompute connects a box channel that takes one compute call and drops before the box answers it.
func dropFirstCompute(t *testing.T, s *Service, ctx context.Context, caller contract.Principal) contract.ComputeCall {
	t.Helper()
	first, cancel := context.WithCancel(ctx)
	messages, problem := testChannel(t, s, first, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case message := <-messages:
			if call, ok := message.Body.(contract.ComputeCall); ok {
				cancel()
				for range messages {
				}
				return call
			}
		case <-deadline:
			t.Fatal("the call did not go out")
		}
	}
}

// More calls than any channel holds, made while the box is away, all go out when it connects, and each runs once.
func TestManyCallsWaitForTheBoxAndRunOnce(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	const n = 100
	done := make(chan *contract.Error, n)
	for i := range n {
		go func() {
			_, problem := tool(ctx, s, conversation(session, "w1"), toolRequest("turn_a", fmt.Sprintf("toolu_%d", i), "bash", map[string]string{"command": "echo ran >> count.txt"}))
			done <- problem
		}()
	}
	waitFor(t, func() bool { return s.computePending(session) == n })
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	for range n {
		select {
		case problem := <-done:
			if problem != nil {
				t.Fatal(problem)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a call waited after the box came back")
		}
	}
	if data, _ := os.ReadFile(filepath.Join(box.dir, "count.txt")); strings.Count(string(data), "ran\n") != n {
		t.Fatalf("ran %d times", strings.Count(string(data), "ran\n"))
	}
}

// A call given up while the box is away never goes out again: the box that comes back hears only to stop waiting for it.
func TestACallGivenUpWhileTheBoxIsAwayNeverGoesOutAgain(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(callCtx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "late.txt", "content": "x"}))
		done <- problem
	}()
	if call := dropFirstCompute(t, s, ctx, caller); call.Tool == nil || call.Tool.Call != "toolu_1" {
		t.Fatalf("first call %+v", call)
	}
	cancel()
	if problem := <-done; problem == nil {
		t.Fatal("an abandoned call answered")
	}
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	select {
	case call := <-box.calls:
		if call.Tool != nil || call.Cancel != "toolu_1" {
			t.Fatalf("the box got %+v", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the box was not told to stop waiting")
	}
	waitFor(t, func() bool { return s.computePending(session) == 0 })
	if _, err := os.Stat(filepath.Join(box.dir, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("an abandoned write ran: %v", err)
	}
}

// A turn's end in compute retires its calls still queued, and refuses any it makes after: none goes out once it ended.
func TestATurnsEndRetiresItsQueuedCalls(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	c := conversation(session, "w1")
	queued := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "queued.txt", "content": "x"}))
		queued <- problem
	}()
	waitFor(t, func() bool { return s.computePending(session) == 1 })
	type jobs struct {
		jobs []contract.ShellJobID
		err  error
	}
	ended := make(chan jobs, 1)
	go func() {
		running, _, err := s.computeJobs(ctx, session, "w1", "turn_a")
		ended <- jobs{running, err}
	}()
	if problem := <-queued; problem == nil || problem.Code != contract.ErrStale || !strings.Contains(problem.Message, "did not run") {
		t.Fatalf("queued call: %v", problem)
	}
	if _, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_2", "write", map[string]string{"path": "after.txt", "content": "x"})); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("a call after the turn's end: %v", problem)
	}
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	if got := <-ended; got.err != nil || len(got.jobs) != 0 {
		t.Fatalf("jobs %v, %v", got.jobs, got.err)
	}
	if call := <-box.calls; !call.Jobs {
		t.Fatalf("the box got %+v", call)
	}
	for _, name := range []string{"queued.txt", "after.txt"} {
		if _, err := os.Stat(filepath.Join(box.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was written: %v", name, err)
		}
	}
}

// A call that went out on a channel that dropped is not sent again once its turn ended, and its outcome is unknown: only a
// call that never went out is said not to have run.
func TestACallLostWhenItsTurnEndsIsNotSentAgain(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	lost := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "lost.txt", "content": "x"}))
		lost <- problem
	}()
	dropFirstCompute(t, s, ctx, caller)
	ended := make(chan error, 1)
	go func() {
		_, _, err := s.computeJobs(ctx, session, "w1", "turn_a")
		ended <- err
	}()
	waitFor(t, func() bool { return s.computePending(session) == 2 })
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if problem := <-lost; problem == nil || problem.Code != contract.ErrStale || !strings.Contains(problem.Message, "outcome is unknown") {
		t.Fatalf("lost call: %v", problem)
	}
	if call := <-box.calls; !call.Jobs {
		t.Fatalf("the box got %+v", call)
	}
	if _, err := os.Stat(filepath.Join(box.dir, "lost.txt")); !os.IsNotExist(err) {
		t.Fatalf("the lost write ran after its turn: %v", err)
	}
}

// A turn's end waits for a write's answer still on its way from the box: the write's caller gets the result it had, and the
// write runs once.
func TestATurnsEndWaitsForAnAnswerOnItsWay(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	box := newComputeBox(t, s, session, "w1")
	release := make(chan struct{})
	send := box.server.Answer
	box.server.Answer = func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
		if answer.Tool != nil {
			<-release
		}
		return send(ctx, answer)
	}
	messages, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}
	box.serve(ctx, messages)
	wrote := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo ran >> count.txt"}))
		wrote <- problem
	}()
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(box.dir, "count.txt"))
		return string(data) == "ran\n"
	})
	ended := make(chan error, 1)
	go func() {
		_, _, err := s.computeJobs(ctx, session, "w1", "turn_a")
		ended <- err
	}()
	<-box.calls // the write
	<-box.calls // the turn's end
	close(release)
	if problem := <-wrote; problem != nil {
		t.Fatalf("the write's caller: %v", problem)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(box.dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}

// A session's close retires its queue at once: a caller whose call never went out hears it did not run, one whose call went
// out hears its outcome is unknown, and nothing is left queued.
func TestASessionsCloseRetiresItsCalls(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	c := conversation(session, "w1")
	sent := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "a.txt", "content": "x"}))
		sent <- problem
	}()
	dropFirstCompute(t, s, ctx, caller)
	queued := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(ctx, s, c, toolRequest("turn_a", "toolu_2", "write", map[string]string{"path": "b.txt", "content": "x"}))
		queued <- problem
	}()
	waitFor(t, func() bool { return s.computePending(session) == 2 })
	s.SessionClosed(session)
	for name, got := range map[string]chan *contract.Error{"outcome is unknown": sent, "did not run": queued} {
		select {
		case problem := <-got:
			if problem == nil || !strings.Contains(problem.Message, name) {
				t.Fatalf("want %q: %v", name, problem)
			}
		case <-time.After(time.Second):
			t.Fatalf("a caller waited past the close (%s)", name)
		}
	}
	if n := s.computePending(session); n != 0 {
		t.Fatalf("%d calls left queued", n)
	}
}

// The end of a job that ends during job output is reported as silent, so an answer the engine no longer has a call for wakes
// the session with the result, once however often the box sends it. An answer that reached its call wakes nobody.
func TestADroppedJobEndWakesTheSession(t *testing.T) {
	for _, dropped := range []bool{true, false} {
		t.Run(fmt.Sprintf("dropped=%v", dropped), func(t *testing.T) {
			s, _, session, ctx := setup(t)
			caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
			box := newComputeBox(t, s, session, "w1")
			timers, reports := make(chan time.Duration, 4096), make(chan contract.ShellJobEndedRequest, 1)
			jobs := shell.New(shell.Config{
				After:  func(d time.Duration) <-chan time.Time { timers <- d; return time.After(d) },
				Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
			})
			t.Cleanup(jobs.Close)
			box.server.Executor = compute.New(jobs)
			send, answers := box.server.Answer, make(chan contract.ComputeAnswerRequest, 16)
			box.server.Answer = func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
				err := send(ctx, answer)
				answers <- answer
				return err
			}
			messages, problem := testChannel(t, s, ctx, caller)
			if problem != nil {
				t.Fatal(problem)
			}
			box.serve(ctx, messages)
			c := conversation(session, "w1")
			moved := make(chan contract.ToolResult, 1)
			go func() {
				result, _ := tool(ctx, s, c, toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "touch started; until [ -e go ]; do sleep 0.02; done; echo built"}))
				moved <- result
			}()
			waitFor(t, func() bool { _, err := os.Stat(filepath.Join(box.dir, "started")); return err == nil })
			if _, problem := s.Compute(ctx, c, contract.ComputeCall{Turn: "turn_a", StepAside: &contract.Interrupt{Kind: contract.InterruptOwner}}); problem != nil {
				t.Fatal(problem)
			}
			var job struct{ Job string }
			if err := json.Unmarshal((<-moved).Structured, &job); err != nil {
				t.Fatal(err)
			}
			for len(timers) > 0 {
				<-timers
			}
			read := make(chan contract.ToolResult, 1)
			go func() {
				result, _ := tool(ctx, s, c, toolRequest("turn_a", "toolu_2", "job", map[string]string{"action": "output", "job": job.Job}))
				read <- result
			}()
			for d := range timers { // job output is waiting once it set its limit
				if d == 30*time.Second {
					break
				}
			}
			if dropped { // as a crash does
				s.computeCalls.mu.Lock()
				s.computeCalls.sessions = nil
				s.computeCalls.mu.Unlock()
			}
			if err := os.WriteFile(filepath.Join(box.dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if report := <-reports; !report.Silent {
				t.Fatal("the end was not silent")
			}
			var answer contract.ComputeAnswerRequest
			for answer = range answers {
				if answer.Tool != nil && strings.Contains(answer.Tool.Content[0].Text, "built") {
					break
				}
			}
			want := 0
			if dropped {
				want = 1
				if err := send(ctx, answer); err != nil { // the box retries after a lost reply
					t.Fatal(err)
				}
			} else if result := <-read; !strings.Contains(result.Content[0].Text, "built") {
				t.Fatalf("job output = %+v", result)
			}
			var wakes int
			if err := s.store.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.type='session.notice' AND d.wake=1 AND d.to_id=?
				AND instr(CAST(e.body AS TEXT),'built')>0 AND instr(CAST(e.body AS TEXT),?)>0`, session, job.Job).Scan(&wakes); err != nil {
				t.Fatal(err)
			}
			if wakes != want {
				t.Fatalf("wakes = %d, want %d", wakes, want)
			}
		})
	}
}

// A script that read a job's end says so in its details, so its lost answer wakes the session too. Any other script's does not.
func TestADroppedScriptAnswerWithAJobEndWakesTheSession(t *testing.T) {
	s, _, session, ctx := setup(t)
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	for id, details := range map[string]string{"compute_end": `{"calls":[],"wake_skipped":true}`, "compute_plain": `{"calls":[]}`} {
		result := contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: id + " built"}}, Details: json.RawMessage(details)}
		if _, problem := s.ComputeAnswer(ctx, caller, contract.ComputeAnswerRequest{ID: id, Tool: &result}); problem != nil {
			t.Fatal(problem)
		}
	}
	var wakes int
	var text string
	if err := s.store.Read().QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(CAST(e.body AS TEXT)),'') FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.type='session.notice' AND d.wake=1 AND d.to_id=?`, session).Scan(&wakes, &text); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 || !strings.Contains(text, "compute_end built") {
		t.Fatalf("%d wakes, %s", wakes, text)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
