package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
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
	b := &computeBox{dir: t.TempDir(), calls: make(chan contract.ComputeCall, 64)}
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
	// An agent's conversation reaches no compute yet.
	agent := c
	agent.Agent = "advisor"
	if _, problem := tool(ctx, s, agent, toolRequest("turn_a", "toolu_3", "write", map[string]string{"path": "agent.txt", "content": "x"})); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("agent call: %v", problem)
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
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan *contract.Error, 1)
	go func() {
		_, problem := tool(callCtx, s, conversation(session, "w1"), toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo start; sleep 30"}))
		done <- problem
	}()
	<-box.calls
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
