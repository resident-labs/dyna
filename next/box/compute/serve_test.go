package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// A request delivered again is answered once and never run again, while its answer is on its way or after: the engine
// sends one again on a new channel when the old one dropped.
func TestARequestDeliveredAgainRunsOnce(t *testing.T) {
	s, a, _ := newServer(t)
	release := make(chan struct{})
	var attached, answered atomic.Int32
	s.Attach = func(_ context.Context, input contract.TurnInput) (contract.TurnInput, error) {
		attached.Add(1)
		return input, nil
	}
	s.Answer = func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
		<-release
		answered.Add(1)
		return a.send(ctx, answer)
	}
	ctx := context.Background()
	attach := contract.ComputeCall{ID: "attach", Workspace: "w1", Turn: "turn_a", Attach: &contract.TurnInput{Text: "hi"}}
	s.Handle(ctx, attach)
	s.Handle(ctx, attach) // while its answer is on its way
	close(release)
	a.wait(t, "attach")
	s.Handle(ctx, contract.ComputeCall{ID: "jobs", Workspace: "w1", Turn: "turn_a", Jobs: true})
	a.wait(t, "jobs")
	s.Handle(ctx, attach)              // after it was answered, and its turn ended
	time.Sleep(100 * time.Millisecond) // what would answer again has had its chance
	if attached.Load() != 1 || answered.Load() != 2 {
		t.Fatalf("attached %d times, %d answers", attached.Load(), answered.Load())
	}
}

// A turn's end refuses its later calls: none of them runs.
func TestASealedTurnRefusesLaterCalls(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	s.Handle(ctx, contract.ComputeCall{ID: "jobs", Workspace: "w1", Turn: "turn_a", Jobs: true})
	a.wait(t, "jobs")
	s.Handle(ctx, computeTool("late", "turn_a", "toolu_1", "write", map[string]string{"path": "late.txt", "content": "x"}))
	if answer := a.wait(t, "late"); answer.Error == nil || answer.Error.Code != contract.ErrStale || answer.Error.Message != Sealed {
		t.Fatalf("late call: %+v", answer)
	}
	if _, err := os.Stat(filepath.Join(dir, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("a sealed turn's call ran: %v", err)
	}
}

// An active turn is kept however many others come and end; only ended turns are let go, past keptEnded. A request for
// the active turn's running call then still joins it, and its end still joins its answers.
func TestAnActiveTurnIsKeptWhileManyEnd(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	started := filepath.Join(dir, "started")
	if err := syscall.Mkfifo(started, 0o600); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, computeTool("run", "turn_active", "toolu_1", "bash", map[string]string{"command": "echo go > started; echo ran >> count.txt; sleep 30"}))
	if _, err := os.ReadFile(started); err != nil {
		t.Fatal(err)
	}
	for n := range keptEnded * 2 {
		turn := fmt.Sprintf("turn_%d", n)
		s.Handle(ctx, computeTool(turn+"_call", turn, "toolu_1", "job", map[string]string{"action": "list"}))
		s.Handle(ctx, contract.ComputeCall{ID: turn + "_jobs", Workspace: "w1", Turn: contract.TurnID(turn), Jobs: true})
		a.wait(t, turn+"_jobs")
	}
	waitUntil(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.turns) == keptEnded+1
	})
	s.mu.Lock()
	active := s.turns["turn_active"]
	s.mu.Unlock()
	if active == nil || active.sealed {
		t.Fatalf("the active turn was let go: %+v", active)
	}
	s.Handle(ctx, computeTool("retry", "turn_active", "toolu_1", "bash", map[string]string{"command": "echo go > started; echo ran >> count.txt; sleep 30"}))
	s.Handle(ctx, contract.ComputeCall{ID: "end", Workspace: "w1", Turn: "turn_active", Jobs: true})
	end := a.wait(t, "end")
	for _, id := range []string{"run", "retry"} {
		if answer := a.wait(t, id); answer.Tool == nil || !strings.Contains(answer.Tool.Content[0].Text, "job_") {
			t.Fatalf("%s: %+v", id, answer)
		}
	}
	if len(end.Jobs) != 1 {
		t.Fatalf("jobs %+v", end)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}

// A turn is let go only once its end was answered: one whose end waits on a write's answer is kept, so the write delivered
// again is fenced, not run.
func TestATurnIsLetGoOnlyOnceItsEndIsAnswered(t *testing.T) {
	s, a, dir := newServer(t)
	release := make(chan struct{})
	s.Answer = func(ctx context.Context, answer contract.ComputeAnswerRequest) error {
		if answer.ID == "write" {
			<-release
		}
		return a.send(ctx, answer)
	}
	ctx := context.Background()
	write := computeTool("write", "turn_held", "toolu_1", "bash", map[string]string{"command": "echo ran >> count.txt"})
	s.Handle(ctx, write)
	waitUntil(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, "count.txt"))
		return string(data) == "ran\n"
	})
	s.Handle(ctx, contract.ComputeCall{ID: "end", Workspace: "w1", Turn: "turn_held", Jobs: true})
	for n := range keptEnded + 5 {
		turn := contract.TurnID(fmt.Sprintf("turn_%d", n))
		s.Handle(ctx, contract.ComputeCall{ID: string(turn), Workspace: "w1", Turn: turn, Jobs: true})
		a.wait(t, string(turn))
	}
	s.Handle(ctx, write) // delivered again while its answer is on its way
	close(release)
	a.wait(t, "end")
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}

// Held results stay within keptResultBytes however many calls one turn makes; a call named again after its result was let
// go is refused, never run again.
func TestHeldResultsAreBounded(t *testing.T) {
	s, a, dir := newServer(t)
	ctx := context.Background()
	// A noise image, which compresses to nothing: each read of it holds about 4 MB, its data and the structured copy.
	noise := image.NewRGBA(image.Rect(0, 0, 640, 640))
	chacha := rand.NewChaCha8([32]byte{1})
	_, _ = chacha.Read(noise.Pix)
	var data bytes.Buffer
	if err := png.Encode(&data, noise); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "noise.png"), data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, computeTool("first", "turn_a", "toolu_first", "bash", map[string]string{"command": "echo ran >> count.txt"}))
	a.wait(t, "first")
	for n := range keptResultBytes/data.Len() + 2 {
		id := fmt.Sprintf("read_%d", n)
		s.Handle(ctx, computeTool(id, "turn_a", id, "read", map[string]string{"path": "noise.png"}))
		if answer := a.wait(t, id); answer.Tool == nil || len(answer.Tool.Content) == 0 || answer.Tool.Content[len(answer.Tool.Content)-1].Type != "image" {
			t.Fatalf("read: %+v", answer.Error)
		}
	}
	waitUntil(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.heldBytes <= keptResultBytes
	})
	s.Handle(ctx, computeTool("again", "turn_a", "toolu_first", "bash", map[string]string{"command": "echo ran >> count.txt"}))
	if answer := a.wait(t, "again"); answer.Error == nil || answer.Error.Message != Forgotten || answer.Tool != nil {
		t.Fatalf("answer %+v", answer.Error)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "count.txt")); string(data) != "ran\n" {
		t.Fatalf("ran %q", data)
	}
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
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

// A workflow agent's post goes to its own turn, from its own folder, once however often it is sent; a scope with no agent
// has no post tool.
func TestAnAgentsPostGoesToItsTurnOnce(t *testing.T) {
	s, a, dir := newServer(t)
	var mu sync.Mutex
	var posts []string
	s.Post = func(_ context.Context, agent contract.AgentID, from, text string, paths []string) error {
		mu.Lock()
		defer mu.Unlock()
		posts = append(posts, fmt.Sprintf("%s %s %s %v", agent, from, text, paths))
		return nil
	}
	ctx := context.Background()
	scope := contract.ToolScope{Dir: dir, Worker: true, Tools: contract.AgentReadOnlyTools, Agent: "toolu_agent"}
	postCall := func(id string, scope contract.ToolScope) contract.ComputeCall {
		call := computeTool(id, "turn_a", "toolu_post", "post", map[string]any{"text": "found it", "paths": []string{"notes.md"}})
		call.Scope = scope
		return call
	}
	s.Handle(ctx, postCall("p1", scope))
	s.Handle(ctx, postCall("p2", scope))
	for _, id := range []string{"p1", "p2"} {
		if answer := a.wait(t, id); answer.Error != nil || answer.Tool == nil || answer.Tool.Content[0].Text != "Posted." {
			t.Fatalf("%s: %+v", id, answer)
		}
	}
	scope.Agent = ""
	s.Handle(ctx, computeTool("p3", "turn_b", "toolu_post", "post", map[string]any{"text": "x"}))
	if answer := a.wait(t, "p3"); answer.Tool == nil || !strings.HasPrefix(answer.Tool.Error, "Unknown tool") {
		t.Fatalf("a session's post: %+v", answer)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 1 || posts[0] != "toolu_agent "+dir+" found it [notes.md]" {
		t.Fatalf("posts %v", posts)
	}
}
