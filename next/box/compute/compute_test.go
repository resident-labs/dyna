package compute

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
)

func newExecutor(t *testing.T, config shell.Config) *Executor {
	t.Helper()
	if config.After == nil {
		config.After = time.After
	}
	if config.Report == nil {
		config.Report = func(contract.ShellJobEndedRequest) error { return nil }
	}
	jobs := shell.New(config)
	t.Cleanup(jobs.Close)
	return New(jobs)
}

func call(t *testing.T, d Dispatcher, turn contract.TurnID, tool string, args any) contract.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return d.Call(context.Background(), contract.ToolRequest{Turn: turn, Call: "call_" + tool, Tool: tool, Args: raw})
}

func text(result contract.ToolResult) string {
	var b strings.Builder
	for _, block := range result.Content {
		b.WriteString(block.Text)
	}
	return b.String()
}

// Two tool users with the same relative paths, calling at once, each see only their own folder.
func TestScopesWithTheSamePathsNeverMix(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	scopes := []contract.ToolScope{{Dir: t.TempDir()}, {Dir: t.TempDir()}}
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i, scope := range scopes {
		for n := range 8 {
			wg.Go(func() {
				d := e.Bind(scope)
				turn := contract.TurnID(fmt.Sprintf("turn_%d", i))
				path := fmt.Sprintf("notes/%d.txt", n)
				want := fmt.Sprintf("scope %d file %d", i, n)
				if r := call(t, d, turn, "write", map[string]string{"path": path, "content": want + "\n"}); r.Error != "" || r.IsError {
					failures <- fmt.Sprintf("write %d/%d: %+v", i, n, r)
					return
				}
				if r := call(t, d, turn, "edit", map[string]any{"path": path, "edits": []map[string]string{{"oldText": "file", "newText": "edited"}}}); r.Error != "" || r.IsError {
					failures <- fmt.Sprintf("edit %d/%d: %+v", i, n, r)
					return
				}
				want = strings.Replace(want, "file", "edited", 1)
				if got := text(call(t, d, turn, "read", map[string]string{"path": path})); !strings.Contains(got, want) {
					failures <- fmt.Sprintf("read %d/%d = %q, want %q", i, n, got, want)
				}
				if got := text(call(t, d, turn, "bash", map[string]string{"command": "cat " + path, "cwd": "."})); !strings.Contains(got, want) || !strings.Contains(got, "exit 0") {
					failures <- fmt.Sprintf("bash %d/%d = %q, want %q", i, n, got, want)
				}
			})
		}
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	for i, scope := range scopes {
		data, err := os.ReadFile(filepath.Join(scope.Dir, "notes/3.txt"))
		if err != nil || string(data) != fmt.Sprintf("scope %d edited 3\n", i) {
			t.Fatalf("scope %d holds %q, %v", i, data, err)
		}
	}
}

// A read returns the image's bytes, and shrinks it to the limit the model sends.
func TestReadKeepsImageBytesAndTakesTheModelsLimit(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	d := e.Bind(contract.ToolScope{Dir: dir})
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 64, 32))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	r := call(t, d, "turn_a", "read", map[string]string{"path": "shot.png"})
	var images []contract.ToolContent
	for _, block := range r.Content {
		if block.Type == "image" {
			images = append(images, block)
		}
	}
	if r.Error != "" || len(images) != 1 || images[0].MimeType != "image/png" || images[0].Data != base64.StdEncoding.EncodeToString(data.Bytes()) {
		t.Fatalf("image read: %+v", r)
	}
	raw, _ := json.Marshal(map[string]string{"path": "shot.png"})
	small := d.Call(context.Background(), contract.ToolRequest{Turn: "turn_a", Tool: "read", Args: raw, ImageResize: &contract.ImageResize{MaxWidth: 16, MaxHeight: 16}})
	for _, block := range small.Content {
		if block.Type != "image" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(block.Data)
		if err != nil {
			t.Fatal(err)
		}
		config, _, err := image.DecodeConfig(bytes.NewReader(decoded))
		if err != nil || config.Width > 16 || config.Height > 16 {
			t.Fatalf("resized image %dx%d, %v", config.Width, config.Height, err)
		}
		return
	}
	t.Fatalf("no image in %+v", small)
}

// Read is capped as a PiG session caps it, and says so in its description, for every harness.
func TestReadIsCappedAsTheSessionsRead(t *testing.T) {
	if got := Tools(false, nil)[0].Description; !strings.Contains(got, "1000 lines or 25.0KB") {
		t.Fatalf("read description %q", got)
	}
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "long.txt"), []byte(strings.Repeat("line\n", 1500)), 0600); err != nil {
		t.Fatal(err)
	}
	got := text(call(t, e.Bind(contract.ToolScope{Dir: dir}), "turn_a", "read", map[string]string{"path": "long.txt"}))
	if !strings.Contains(got, "Showing lines 1-1000 of 1501") {
		t.Fatalf("read of 1500 lines ends %q", got[max(0, len(got)-200):])
	}
}

// An edit records its diff, and takes the shapes PiG's agent loop prepares for every harness.
func TestEditRecordsItsDiffAndTakesPreparedShapes(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	d := e.Bind(contract.ToolScope{Dir: dir})
	if r := call(t, d, "turn_a", "write", map[string]string{"path": "a.txt", "content": "one\ntwo\n"}); r.Error != "" {
		t.Fatal(r.Error)
	}
	r := call(t, d, "turn_a", "edit", map[string]string{"path": "a.txt", "oldText": "two", "newText": "TWO"})
	var details struct{ Diff string }
	if r.Error != "" || r.IsError || json.Unmarshal(r.Details, &details) != nil || !strings.Contains(details.Diff, "TWO") {
		t.Fatalf("edit: %+v", r)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(data) != "one\nTWO\n" {
		t.Fatalf("file %q", data)
	}
}

func TestRefusalsAreCallErrors(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	d := e.Bind(contract.ToolScope{Dir: t.TempDir()})
	for tool, args := range map[string]any{
		"nope": map[string]string{},
		"bash": map[string]string{"command": "sleep 5"},
		"job":  map[string]string{"action": "output", "job": "job_000000000000"},
	} {
		if r := call(t, d, "turn_a", tool, args); r.Error == "" || len(r.Content) != 0 {
			t.Errorf("%s: %+v", tool, r)
		}
	}
	// A file tool's own failure is its result, as PiG gives it.
	if r := call(t, d, "turn_a", "read", map[string]string{"path": "missing.txt"}); r.Error != "" || !r.IsError || !strings.Contains(text(r), "ENOENT") {
		t.Errorf("read of a missing file: %+v", r)
	}
	if r := call(t, d, "turn_a", "edit", map[string]string{"path": "a.txt"}); r.Error != "" || !r.IsError || !strings.Contains(text(r), "edits must contain at least one replacement") {
		t.Errorf("edit without edits: %+v", r)
	}
}

// A turn's second output check of a running job answers at once; the next turn's first check waits again. A worker's
// check waits for the job's end.
func TestJobOutputChecksBelongToTheirTurn(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "release")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	var waits atomic.Int32
	e := newExecutor(t, shell.Config{After: func(d time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		if d == 30*time.Second {
			waits.Add(1)
			ch <- time.Time{}
		}
		return ch
	}})
	d := e.Bind(contract.ToolScope{Dir: t.TempDir()})
	var started shell.Result
	if r := call(t, d, "turn_a", "bash", map[string]string{"command": "cat " + pipe}); json.Unmarshal(r.Structured, &started) != nil || !started.Running {
		t.Fatalf("bash: %+v", r)
	}
	output := map[string]string{"action": "output", "job": string(started.Job)}
	call(t, d, "turn_a", "job", output)
	if got := text(call(t, d, "turn_a", "job", output)); !strings.Contains(got, "you already checked it this turn") || waits.Load() != 2 {
		t.Fatalf("second check: %q after %d waits", got, waits.Load())
	}
	call(t, d, "turn_b", "job", output)
	if waits.Load() != 3 {
		t.Fatalf("next turn's check did not wait: %d waits", waits.Load())
	}
	worker := make(chan contract.ToolResult, 1)
	go func() {
		worker <- call(t, e.Bind(contract.ToolScope{Dir: t.TempDir(), Worker: true}), "run_a", "job", output)
	}()
	select {
	case r := <-worker:
		t.Fatalf("a worker's check returned before the job ended: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(pipe, []byte("done\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := text(<-worker); !strings.Contains(got, "done") || !strings.Contains(got, "exit 0") {
		t.Fatalf("worker's check: %q", got)
	}
}

// Steering moves a foreground command aside; cancelling the call leaves the command running in the background.
func TestStepAsideAndCancel(t *testing.T) {
	jobs := shell.New(shell.Config{After: time.After, Report: func(contract.ShellJobEndedRequest) error { return nil }})
	t.Cleanup(jobs.Close)
	dir := t.TempDir()
	d := New(jobs).Bind(contract.ToolScope{Dir: dir})
	// The command says it started through a fifo, whose read waits for it.
	started := filepath.Join(dir, "started")
	if err := syscall.Mkfifo(started, 0o600); err != nil {
		t.Fatal(err)
	}
	command := map[string]string{"command": "echo start > started; sleep 30"}
	done := make(chan contract.ToolResult, 1)
	go func() { done <- call(t, d, "turn_a", "bash", command) }()
	if _, err := os.ReadFile(started); err != nil {
		t.Fatal(err)
	}
	jobs.StepAside(contract.Interrupt{Kind: contract.InterruptOwner})
	if got := text(<-done); !strings.Contains(got, shell.SteppedNote) {
		t.Fatalf("stepped aside: %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	raw, _ := json.Marshal(command)
	cancelled := make(chan contract.ToolResult, 1)
	go func() { cancelled <- d.Call(ctx, contract.ToolRequest{Turn: "turn_a", Tool: "bash", Args: raw}) }()
	if _, err := os.ReadFile(started); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case r := <-cancelled:
		var answer shell.Result
		if json.Unmarshal(r.Structured, &answer) != nil || !answer.Running {
			t.Fatalf("cancelled call: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled call kept waiting")
	}
}

// The executor's job memory stays bounded however many turns call it.
func TestJobMemoryIsBounded(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	for n := range keptTurns + 10 {
		e.reader(contract.TurnID(fmt.Sprintf("turn_%d", n)))
	}
	if len(e.readers) != keptTurns || len(e.turns) != keptTurns || e.turns[0] != "turn_10" {
		t.Fatalf("%d readers, %d turns, oldest %s", len(e.readers), len(e.turns), e.turns[0])
	}
}

// A text-only model's read still returns the image, and says the model's request leaves it out, as PiG's read does.
func TestReadForATextOnlyModelSaysTheImageIsLeftOut(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"path": "shot.png"})
	for _, textOnly := range []bool{false, true} {
		r := e.Bind(contract.ToolScope{Dir: dir}).Call(context.Background(), contract.ToolRequest{Turn: "turn_a", Tool: "read", Args: raw, TextOnly: textOnly})
		if said := strings.Contains(text(r), "does not support images"); said != textOnly || len(r.Content) != 2 {
			t.Fatalf("text only %v: %+v", textOnly, r)
		}
	}
}

// A call whose turn stopped before it began changes nothing.
func TestACallCancelledBeforeItBeginsDoesNothing(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, _ := json.Marshal(map[string]string{"path": "late.txt", "content": "late\n"})
	if r := e.Bind(contract.ToolScope{Dir: dir}).Call(ctx, contract.ToolRequest{Turn: "turn_a", Tool: "write", Args: raw}); r.Error != NotRun {
		t.Fatalf("cancelled write: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("a cancelled write landed: %v", err)
	}
}

// A scope's Tools are all its user may call: an agent's read-only grant finds and reads, and changes nothing.
func TestAScopeCallsOnlyTheToolsItGrants(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	// A checkout, as an agent's folder is: the box's fd is too old for PiG's find outside one.
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "main.go"), []byte("package main\n// needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := e.Bind(contract.ToolScope{Dir: dir, Worker: true, Tools: contract.AgentReadOnlyTools})
	granted := map[string]map[string]string{"ls": {"path": "src"}, "read": {"path": "src/main.go"}}
	// grep and find run rg and fd, which the box image has and a CI runner may not.
	for tool, args := range map[string]map[string]string{"grep": {"pattern": "needle"}, "find": {"pattern": "*.go"}} {
		if _, err := exec.LookPath(map[string]string{"grep": "rg", "find": "fd"}[tool]); err == nil {
			granted[tool] = args
		}
	}
	for tool, args := range granted {
		if result := call(t, reader, "turn_a", tool, args); result.Error != "" || result.IsError || !strings.Contains(text(result), "main.go") && !strings.Contains(text(result), "needle") {
			t.Fatalf("%s: %+v", tool, result)
		}
	}
	for tool, args := range map[string]map[string]string{"write": {"path": "new.txt", "content": "x"}, "edit": {"path": "src/main.go"}, "bash": {"command": "touch new.txt"}, "job": {"action": "list"}} {
		if result := call(t, reader, "turn_a", tool, args); !strings.HasPrefix(result.Error, "Unknown tool. Valid tools: read, grep, find, ls") {
			t.Fatalf("%s ran for a read-only scope: %+v", tool, result)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("a read-only scope wrote: %v", err)
	}
	// A session's scope names no tools and calls its own five, and grep is not one.
	session := e.Bind(contract.ToolScope{Dir: dir})
	if result := call(t, session, "turn_a", "grep", map[string]string{"pattern": "needle"}); !strings.HasPrefix(result.Error, "Unknown tool. Valid tools: read, write, edit, bash, job") {
		t.Fatalf("grep for a session: %+v", result)
	}
	if names := toolNames(Tools(true, contract.AgentReadOnlyTools)); !slices.Equal(names, contract.AgentReadOnlyTools) {
		t.Fatalf("declared %v", names)
	}
	if names := toolNames(Tools(false, nil)); !slices.Equal(names, []string{"read", "write", "edit", "bash", "job"}) {
		t.Fatalf("declared %v", names)
	}
}

func toolNames(definitions []extension.ToolDefinition) []string {
	var names []string
	for _, definition := range definitions {
		names = append(names, definition.Name)
	}
	return names
}

// A workflow agent's bash is PiG's own: it waits for the command, however long, with the agent's environment ahead of it,
// leaves no job and reaches no host. Its timeout stops the command. A box with no socket for the agent runs nothing.
func TestAnAgentsBashWaitsForItsCommandInItsOwnEnvironment(t *testing.T) {
	e := newExecutor(t, shell.Config{})
	dir := t.TempDir()
	var asked []contract.AgentID
	var open sync.WaitGroup
	e.AgentShell = func(ctx context.Context, agent contract.AgentID) (string, error) {
		asked = append(asked, agent)
		open.Add(1)
		context.AfterFunc(ctx, open.Done)
		return "export AGENT_SOCKET=/run/" + string(agent) + ".sock", nil
	}
	writer := e.Bind(contract.ToolScope{Dir: dir, Worker: true, Tools: contract.AgentTools, Agent: "agent_1"})
	result := call(t, writer, "agent_1", "bash", map[string]any{"command": "sleep 2; echo $AGENT_SOCKET; pwd", "host": "elsewhere"})
	if result.Error != "" || result.IsError || text(result) != "/run/agent_1.sock\n"+dir+"\n" {
		t.Fatalf("%+v", result)
	}
	open.Wait() // the socket closes once its call returned
	if jobs, hosts := e.shell.Running(); len(jobs) != 0 || len(hosts) != 0 {
		t.Fatalf("an agent's command left jobs %v %v", jobs, hosts)
	}
	started := time.Now()
	result = call(t, writer, "agent_1", "bash", map[string]any{"command": "sleep 30", "timeout": 1})
	if !result.IsError && result.Error == "" || time.Since(started) > 10*time.Second {
		t.Fatalf("a timed out command: %+v after %s", result, time.Since(started))
	}
	// A caller that stops waiting, such as an MCP call past its time limit, stops the command.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started = time.Now()
	result = writer.Call(ctx, contract.ToolRequest{Turn: "agent_1", Call: "call_stop", Tool: "bash", Args: json.RawMessage(`{"command":"sleep 30"}`)})
	if !result.IsError && result.Error == "" || time.Since(started) > 10*time.Second {
		t.Fatalf("a command its caller left: %+v after %s", result, time.Since(started))
	}
	if !slices.Equal(asked, []contract.AgentID{"agent_1", "agent_1", "agent_1"}) {
		t.Fatalf("asked %v", asked)
	}
	e.AgentShell = func(context.Context, contract.AgentID) (string, error) { return "", errors.New("no socket") }
	if result := call(t, writer, "agent_1", "bash", map[string]any{"command": "touch ran"}); !strings.Contains(result.Error, "did not run") {
		t.Fatalf("%+v", result)
	}
	e.AgentShell = nil
	if result := call(t, writer, "agent_1", "bash", map[string]any{"command": "touch ran"}); !strings.Contains(result.Error, "did not run") {
		t.Fatalf("%+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) {
		t.Fatalf("a command ran with no socket: %v", err)
	}
	var declared extension.ToolDefinition
	for _, definition := range Tools(true, contract.AgentTools) {
		if definition.Name == "bash" {
			declared = definition
		}
	}
	if strings.Contains(string(declared.Parameters), "host") || strings.Contains(declared.Description, "job") {
		t.Fatalf("an agent's bash declares the session's: %s %s", declared.Description, declared.Parameters)
	}
}

func TestWriteDiffTracksSerializedContents(t *testing.T) {
	dir := t.TempDir()
	d := New(nil).Bind(contract.ToolScope{Dir: dir})
	write := func(text string) string {
		result := call(t, d, "turn_a", "write", map[string]string{"path": "file", "content": text})
		var details struct{ Diff string }
		if result.Error != "" || result.IsError || len(result.Details) != 0 && json.Unmarshal(result.Details, &details) != nil {
			t.Errorf("unexpected write result: %+v", result)
		}
		return details.Diff
	}
	if got := write("before"); got != "+1 before" {
		t.Fatalf("new file: %q", got)
	}
	var group sync.WaitGroup
	var a, b string
	group.Go(func() { a = write("a") })
	group.Go(func() { b = write("b") })
	group.Wait()
	if !(a == "-1 before\n+1 a" && b == "-1 a\n+1 b" || b == "-1 before\n+1 b" && a == "-1 b\n+1 a") {
		t.Fatalf("writes did not match their own replacements: %q %q", a, b)
	}
	for _, contents := range []string{"unchanged", "binary\x00", strings.Repeat("x", maxDiffBytes+1)} {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if got := write("unchanged"); got != "" {
			t.Fatalf("unexpected diff of %d bytes", len(got))
		}
	}
}
