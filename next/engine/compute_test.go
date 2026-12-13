package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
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

// remote is a harness's compute reached through the engine's route for the session's turn in workspace.
func remote(t *testing.T, s *Service, session contract.SessionID, workspace string, scope contract.ToolScope, turn contract.TurnID) *compute.Remote {
	t.Helper()
	server := httptest.NewServer(s.ComputeRoute(session, workspace, scope, turn))
	t.Cleanup(server.Close)
	return compute.NewRemote(&http.Client{Transport: rewrite{server.URL}})
}

// rewrite sends a request for http://dyna to the test server.
type rewrite struct{ url string }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	target, _ := http.NewRequest(req.Method, r.url+req.URL.Path, nil)
	clone.URL, clone.Host = target.URL, target.URL.Host
	return http.DefaultTransport.RoundTrip(clone)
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
	r := remote(t, s, session, "w1", contract.ToolScope{}, "turn_a")
	if result := r.Call(ctx, toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "notes.txt", "content": "from afar\n"})); result.Error != "" || result.IsError {
		t.Fatalf("write: %+v", result)
	}
	result := r.Call(ctx, toolRequest("turn_a", "toolu_2", "bash", map[string]string{"command": "cat notes.txt; pwd"}))
	if result.Error != "" || !strings.Contains(result.Content[0].Text, "from afar") || !strings.Contains(result.Content[0].Text, box.dir) {
		t.Fatalf("bash: %+v", result)
	}
	files, err := r.ReadFiles(ctx, "turn_a", []string{filepath.Join(box.dir, "notes.txt")})
	if err != nil || string(files[filepath.Join(box.dir, "notes.txt")]) != "from afar\n" {
		t.Fatalf("files %v, %v", files, err)
	}
	jobs, hostJobs, err := s.computeJobs(ctx, session, "w1", "turn_a")
	if err != nil || len(jobs) != 0 || len(hostJobs) != 0 {
		t.Fatalf("jobs %v %v, %v", jobs, hostJobs, err)
	}
	// A call names its turn: the route's.
	if result := r.Call(ctx, toolRequest("turn_b", "toolu_3", "write", map[string]string{"path": "other.txt", "content": "x"})); result.Error == "" {
		t.Fatalf("another turn's call ran: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(box.dir, "other.txt")); !os.IsNotExist(err) {
		t.Fatalf("another turn's call wrote: %v", err)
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
	r := remote(t, s, session, "w1", contract.ToolScope{}, "turn_a")
	done := make(chan contract.ToolResult, 1)
	go func() {
		done <- r.Call(ctx, toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo ran >> count.txt"}))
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
	case result := <-done:
		if result.Error != "" {
			t.Fatalf("result %+v", result)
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
	r := remote(t, s, session, "w1", contract.ToolScope{}, "turn_a")
	result := r.Call(ctx, toolRequest("turn_a", "toolu_1", "write", map[string]string{"path": "stale.txt", "content": "x"}))
	if !strings.Contains(result.Error, "compute was replaced") {
		t.Fatalf("result %+v", result)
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
	r := remote(t, s, session, "w1", contract.ToolScope{}, "turn_a")
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan contract.ToolResult, 1)
	go func() {
		done <- r.Call(callCtx, toolRequest("turn_a", "toolu_1", "bash", map[string]string{"command": "echo start; sleep 30"}))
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
