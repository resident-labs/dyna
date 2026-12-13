package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
)

// answers collects what a Server sends the engine.
type answers struct {
	mu   sync.Mutex
	got  map[string]contract.ComputeAnswerRequest
	more chan struct{}
}

func newAnswers() *answers {
	return &answers{got: map[string]contract.ComputeAnswerRequest{}, more: make(chan struct{}, 64)}
}

func (a *answers) send(_ context.Context, answer contract.ComputeAnswerRequest) error {
	a.mu.Lock()
	a.got[answer.ID] = answer
	a.mu.Unlock()
	a.more <- struct{}{}
	return nil
}

func (a *answers) wait(t *testing.T, id string) contract.ComputeAnswerRequest {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		a.mu.Lock()
		answer, ok := a.got[id]
		a.mu.Unlock()
		if ok {
			return answer
		}
		select {
		case <-a.more:
		case <-deadline:
			t.Fatalf("no answer to %s", id)
		}
	}
}

func newServer(t *testing.T) (*Server, *answers, string) {
	t.Helper()
	dir := t.TempDir()
	a := newAnswers()
	return &Server{Executor: newExecutor(t, shell.Config{}), Workspace: "w1", Dir: dir, Answer: a.send}, a, dir
}

func computeTool(id, turn, call, tool string, args any) contract.ComputeCall {
	raw, _ := json.Marshal(args)
	return contract.ComputeCall{ID: id, Workspace: "w1", Turn: contract.TurnID(turn), Tool: &contract.ToolRequest{Turn: contract.TurnID(turn), Call: call, Root: call, Tool: tool, Args: raw}}
}

// A call sent again, while it runs or after it ended, gets the first one's result and runs once.
func TestATurnsCallRunsOnce(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	appendLine := map[string]string{"command": "echo run >> count.txt; sleep 0.3; cat count.txt"}
	s.Handle(ctx, computeTool("c1", "turn_a", "toolu_1", "bash", appendLine))
	s.Handle(ctx, computeTool("c2", "turn_a", "toolu_1", "bash", appendLine))
	first, second := a.wait(t, "c1"), a.wait(t, "c2")
	s.Handle(ctx, computeTool("c3", "turn_a", "toolu_1", "bash", appendLine))
	third := a.wait(t, "c3")
	for _, answer := range []contract.ComputeAnswerRequest{first, second, third} {
		if answer.Error != nil || answer.Tool == nil || answer.Workspace != "w1" || !strings.Contains(answer.Tool.Content[0].Text, "run\n") {
			t.Fatalf("answer %+v", answer)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "run\n" {
		t.Fatalf("ran %q", data)
	}
	// Another call of the turn, or the same call ID in another turn, is a call of its own.
	s.Handle(ctx, computeTool("c4", "turn_b", "toolu_1", "bash", appendLine))
	if answer := a.wait(t, "c4"); !strings.Contains(answer.Tool.Content[0].Text, "run\nrun\n") {
		t.Fatalf("another turn's call: %+v", answer.Tool)
	}
}

// A call meant for another compute process is refused, so nothing meant for a replaced box runs here.
func TestACallForAnotherWorkspaceIsRefused(t *testing.T) {
	s, a, dir := newServer(t)
	call := computeTool("c1", "turn_a", "toolu_1", "write", map[string]string{"path": "stale.txt", "content": "x"})
	call.Workspace = "w0"
	s.Handle(context.Background(), call)
	answer := a.wait(t, "c1")
	if answer.Error == nil || answer.Error.Code != contract.ErrStale || answer.Tool != nil {
		t.Fatalf("answer %+v", answer)
	}
	if _, err := os.Stat(filepath.Join(dir, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("a stale call wrote: %v", err)
	}
}

// An empty folder is the session's checkout; a scope's own folder is its own.
func TestACallRunsInItsScope(t *testing.T) {
	s, a, dir := newServer(t)
	other := t.TempDir()
	s.Handle(context.Background(), computeTool("c1", "turn_a", "toolu_1", "write", map[string]string{"path": "a.txt", "content": "session"}))
	scoped := computeTool("c2", "turn_a", "toolu_2", "write", map[string]string{"path": "a.txt", "content": "worker"})
	scoped.Scope = contract.ToolScope{Dir: other, Worker: true}
	s.Handle(context.Background(), scoped)
	a.wait(t, "c1")
	a.wait(t, "c2")
	for path, want := range map[string]string{filepath.Join(dir, "a.txt"): "session", filepath.Join(other, "a.txt"): "worker"} {
		if data, _ := os.ReadFile(path); string(data) != want {
			t.Fatalf("%s holds %q", path, data)
		}
	}
}

// Cancel stops the wait of a running call: its command goes on as a job, and the call's answer says so.
func TestCancelEndsTheWaitOfARunningCall(t *testing.T) {
	s, a, _ := newServer(t)
	ctx := context.Background()
	s.Handle(ctx, computeTool("c1", "turn_a", "toolu_1", "bash", map[string]string{"command": "echo start; sleep 30"}))
	time.Sleep(200 * time.Millisecond)
	s.Handle(ctx, contract.ComputeCall{ID: "c2", Workspace: "w1", Turn: "turn_a", Cancel: "toolu_1"})
	a.wait(t, "c2")
	answer := a.wait(t, "c1")
	var result shell.Result
	if answer.Tool == nil || json.Unmarshal(answer.Tool.Structured, &result) != nil || !result.Running {
		t.Fatalf("cancelled call: %+v", answer.Tool)
	}
	jobs, _ := s.Executor.shell.Running()
	if len(jobs) != 1 || jobs[0] != result.Job {
		t.Fatalf("running %v, want %s", jobs, result.Job)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "c3", Workspace: "w1", Turn: "turn_a", Jobs: true})
	if listed := a.wait(t, "c3"); len(listed.Jobs) != 1 || listed.Jobs[0] != result.Job {
		t.Fatalf("jobs %+v", listed)
	}
}

func TestStepAsideFilesAndAttach(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	s.Attach = func(_ context.Context, input contract.TurnInput) (contract.TurnInput, error) {
		input.Text += " (stored)"
		return input, nil
	}
	s.Handle(ctx, computeTool("c1", "turn_a", "toolu_1", "bash", map[string]string{"command": "echo start; sleep 30"}))
	time.Sleep(200 * time.Millisecond)
	s.Handle(ctx, contract.ComputeCall{ID: "c2", Workspace: "w1", Turn: "turn_a", StepAside: &contract.Interrupt{Kind: contract.InterruptOwner}})
	if answer := a.wait(t, "c1"); !strings.Contains(answer.Tool.Content[0].Text, shell.SteppedNote) {
		t.Fatalf("stepped: %+v", answer.Tool)
	}
	path := filepath.Join(dir, "shown.txt")
	if err := os.WriteFile(path, []byte("shown"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "c3", Workspace: "w1", Turn: "turn_a", Files: []string{path, filepath.Join(dir, "missing")}})
	if answer := a.wait(t, "c3"); len(answer.Files) != 1 || string(answer.Files[path]) != "shown" {
		t.Fatalf("files %+v", answer)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "c4", Workspace: "w1", Turn: "turn_a", Attach: &contract.TurnInput{Text: "hi"}})
	if answer := a.wait(t, "c4"); answer.Attach == nil || answer.Attach.Text != "hi (stored)" {
		t.Fatalf("attach %+v", answer)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "c5", Workspace: "w1", Turn: "turn_a"})
	if answer := a.wait(t, "c5"); answer.Error == nil || answer.Error.Code != contract.ErrInvalid {
		t.Fatalf("empty call %+v", answer)
	}
}

// A delivered result is let go after keptResults later ones; the call sent again then is refused, never run again. A result
// the engine did not take is held.
func TestALetGoCallIsRefusedNotRunAgain(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	s.Handle(ctx, computeTool("first", "turn_a", "toolu_first", "bash", map[string]string{"command": "echo ran >> count.txt"}))
	a.wait(t, "first")
	for n := range keptResults {
		id := fmt.Sprintf("c%d", n)
		s.Handle(ctx, computeTool(id, "turn_a", id, "job", map[string]string{"action": "list"}))
		a.wait(t, id)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		forgotten := s.turns["turn_a"]["toolu_first"].result == nil
		s.mu.Unlock()
		if forgotten {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first result was not let go")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.Handle(ctx, computeTool("again", "turn_a", "toolu_first", "bash", map[string]string{"command": "echo ran >> count.txt"}))
	if answer := a.wait(t, "again"); answer.Error == nil || answer.Error.Message != Forgotten || answer.Tool != nil {
		t.Fatalf("answer %+v", answer)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
	// An answer the engine did not take keeps its result, however many follow.
	refused := &Server{Executor: s.Executor, Workspace: "w1", Dir: dir, Answer: func(context.Context, contract.ComputeAnswerRequest) error { return errors.New("engine away") }}
	refused.Handle(ctx, computeTool("lost", "turn_b", "toolu_lost", "job", map[string]string{"action": "list"}))
	deadline = time.Now().Add(5 * time.Second)
	for {
		refused.mu.Lock()
		c := refused.turns["turn_b"]["toolu_lost"]
		done, result := c.done, c.result
		refused.mu.Unlock()
		if done {
			if result == nil || len(refused.held) != 0 {
				t.Fatalf("an undelivered result was let go")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The turns whose calls a server remembers stay bounded.
func TestRememberedTurnsAreBounded(t *testing.T) {
	s, a, _ := newServer(t)
	for n := range keptTurns + 5 {
		id := fmt.Sprintf("c%d", n)
		s.Handle(context.Background(), computeTool(id, "turn_"+id, "toolu_1", "job", map[string]string{"action": "list"}))
		a.wait(t, id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.turns) != keptTurns || len(s.order) != keptTurns || s.order[0] != "turn_c5" {
		t.Fatalf("%d turns, oldest %s", len(s.turns), s.order[0])
	}
}

// A Jobs call ends its turn here: a call of the turn still running stops waiting and is answered first, and the answer names
// the job it left, so nothing the turn sent is still on its way.
func TestJobsAnswersAfterTheTurnsCallsEnd(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	started := filepath.Join(dir, "started")
	if err := syscall.Mkfifo(started, 0o600); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, computeTool("run", "turn_a", "toolu_1", "bash", map[string]string{"command": "echo go > started; sleep 30"}))
	if _, err := os.ReadFile(started); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, contract.ComputeCall{ID: "jobs", Workspace: "w1", Turn: "turn_a", Jobs: true})
	jobs := a.wait(t, "jobs")
	a.mu.Lock()
	run, ran := a.got["run"]
	a.mu.Unlock()
	if !ran || run.Tool == nil || !strings.Contains(run.Tool.Content[0].Text, "job_") {
		t.Fatalf("the turn's call was not answered before its jobs: %+v", run)
	}
	if jobs.Error != nil || len(jobs.Jobs) != 1 {
		t.Fatalf("jobs %+v", jobs)
	}
}

// An answer on its way is not settled: Jobs, and a Jobs sent again, wait for a write's answer the engine has not yet taken,
// as they wait for an attach's and for the write's answer to a copy of it sent again. The write runs once.
func TestJobsWaitForEveryAnswerOnItsWay(t *testing.T) {
	s, a, dir := newServer(t)
	release := make(chan struct{})
	var order []string
	var mu sync.Mutex
	s.Answer = func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
		if answer.ID == "write" || answer.ID == "attach" {
			<-release
		}
		mu.Lock()
		order = append(order, answer.ID)
		mu.Unlock()
		return a.send(ctx, answer)
	}
	s.Attach = func(_ context.Context, input contract.TurnInput) (contract.TurnInput, error) { return input, nil }
	ctx := context.Background()
	write := computeTool("write", "turn_a", "toolu_1", "bash", map[string]string{"command": "echo ran >> count.txt"})
	s.Handle(ctx, write)
	s.Handle(ctx, contract.ComputeCall{ID: "attach", Workspace: "w1", Turn: "turn_a", Attach: &contract.TurnInput{Text: "hi"}})
	deadline := time.Now().Add(5 * time.Second)
	for data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n"; data, _ = os.ReadFile(filepath.Join(dir, "count.txt")) {
		if time.Now().After(deadline) {
			t.Fatal("the write did not run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	again := write
	again.ID = "write again"
	s.Handle(ctx, again)
	s.Handle(ctx, contract.ComputeCall{ID: "jobs", Workspace: "w1", Turn: "turn_a", Jobs: true})
	s.Handle(ctx, contract.ComputeCall{ID: "jobs again", Workspace: "w1", Turn: "turn_a", Jobs: true})
	time.Sleep(100 * time.Millisecond) // what would answer early has had its chance
	mu.Lock()
	early := slices.Clone(order)
	mu.Unlock()
	if slices.Contains(early, "jobs") || slices.Contains(early, "jobs again") {
		t.Fatalf("jobs answered while answers were on their way: %v", early)
	}
	close(release)
	a.wait(t, "jobs again")
	a.wait(t, "jobs")
	mu.Lock()
	defer mu.Unlock()
	last := max(slices.Index(order, "write"), slices.Index(order, "attach"), slices.Index(order, "write again"))
	if last < 0 || slices.Index(order, "jobs") < last || slices.Index(order, "jobs again") < last || slices.Index(order, "jobs again") < slices.Index(order, "jobs") {
		t.Fatalf("answers in order %v", order)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}
