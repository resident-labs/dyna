package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

type scriptBox struct {
	t       *testing.T
	exec    *compute.Executor
	jobs    *shell.Server
	dir     string
	scope   contract.ToolScope
	mu      sync.Mutex
	bodies  map[string]string // what the engine got, by path
	notes   []string
	ended   chan contract.ShellJobEndedRequest
	limit   chan time.Time // the foreground limit
	refused string
	hosted  shell.Run // the last command for another machine
}

func newScriptBox(t *testing.T) *scriptBox {
	b := &scriptBox{t: t, dir: t.TempDir(), bodies: map[string]string{}, ended: make(chan contract.ShellJobEndedRequest, 1), limit: make(chan time.Time, 1)}
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		b.mu.Lock()
		b.bodies[r.URL.Path] = string(body)
		refused := b.refused
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if refused != "" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrForbidden, Message: refused})
			return
		}
		_, _ = w.Write([]byte(`{"event":"evt_1","sessions":[{"name":"one"},{"name":"two"}]}`))
	})
	b.jobs = shell.New(shell.Config{
		After: func(d time.Duration) <-chan time.Time {
			if d == 30*time.Second {
				return b.limit
			}
			return time.After(d)
		},
		Report: func(r contract.ShellJobEndedRequest) error { b.ended <- r; return nil },
		Host: func(_ context.Context, r shell.Run, out io.Writer) (int, bool, *contract.Error) {
			b.hosted = r
			_, _ = io.WriteString(out, "from "+string(r.Host))
			return 0, false, nil
		},
		Running: func(r contract.ShellJobRunningRequest) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.notes = append(b.notes, r.Text)
			return nil
		},
	})
	t.Cleanup(b.jobs.Close)
	b.exec = compute.New(b.jobs)
	b.scope = contract.ToolScope{Dir: b.dir}
	calls, err := os.MkdirTemp("", "calls-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(calls) })
	go client.Run(t.Context())
	b.exec.AgentShell = func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentShell(ctx, id, calls, "/shims")
	}
	b.exec.Script = (&codemodeTool{files: b.exec.Bind, jobs: b.jobs, socket: client.sessionShell(calls, nil), agentShell: b.exec.AgentShell, agentSocket: func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentSocket(ctx, calls, id)
	}, storePath: filepath.Join(b.dir, "state", "store.json")}).Call
	return b
}

func (b *scriptBox) call(ctx context.Context, scope contract.ToolScope, code string) contract.ToolResult {
	args, _ := json.Marshal(map[string]string{"code": code, "title": "Test script"})
	return b.exec.Call(ctx, scope, contract.ToolRequest{Turn: "turn_1", Call: "call_1", Root: "call_1", Tool: "exec", Args: args})
}

func (b *scriptBox) run(code string) (string, contract.ToolResult) {
	b.t.Helper()
	result := b.call(b.t.Context(), b.scope, code)
	if result.Error != "" {
		b.t.Fatal(result.Error)
	}
	return result.Content[0].Text, result
}

func (b *scriptBox) want(code string, parts ...string) {
	b.t.Helper()
	text, _ := b.run(code)
	for _, part := range parts {
		if !strings.Contains(text, part) {
			b.t.Fatalf("%q is not in:\n%s", part, text)
		}
	}
}

func TestScriptCallsTools(t *testing.T) {
	b := newScriptBox(t)
	text, result := b.run(`
await tools.write({ path: "a.txt", content: "first" })
const [file, shell] = await Promise.all([tools.read({ path: "a.txt" }), tools.bash({ command: "cat a.txt; exit 3", description: "Show it" })])
text(file, shell.output, shell.exit_code)
const { sessions } = await dyna.session.list({})
text(sessions.map(s => s.name))
text((await dyna.post({ text: "hi", paths: [] })).event)
console.log({ done: true })`)
	if !strings.HasPrefix(text, "first first 3\n[\"one\",\"two\"]\nevt_1\n{\"done\":true}\n[job ") || !strings.Contains(text, "exit 0]") {
		t.Fatal(text)
	}
	var details struct{ Calls []scriptCallRecord }
	if err := json.Unmarshal(result.Details, &details); err != nil || len(details.Calls) != 5 || details.Calls[0].Name != "write" || details.Calls[4].Name != "dyna.post" || details.Calls[4].Status != contract.TranscriptCallOK {
		t.Fatalf("%v %s", err, result.Details)
	}
	if post := b.bodies["/v1/post"]; !strings.Contains(post, `"toolCallId":"call_1"`) {
		t.Fatal(post)
	}
}

func TestScriptShowsWhatItReturns(t *testing.T) {
	b := newScriptBox(t)
	b.want(`text("first"); return { ids: [1, 2] }`, "first\n{\"ids\":[1,2]}\n[job ", "exit 0]")
	if text, _ := b.run(`text("only"); return`); !strings.HasPrefix(text, "only\n[job ") {
		t.Fatal(text)
	}
}

func TestScriptFailureStatus(t *testing.T) {
	b := newScriptBox(t)
	for _, tc := range []struct {
		code   string
		failed bool
	}{
		{"text(", true},
		{"throw new Error('broke')", true},
		{"await tools.read({path:'missing'})", true},
		{"try { await tools.read({path:'missing'}) } catch {}", false},
		{"text(await tools.bash({command:'exit 1'}))", false},
	} {
		if text, result := b.run(tc.code); result.IsError != tc.failed {
			t.Errorf("%s: IsError=%v: %s", tc.code, result.IsError, text)
		}
	}
}

func TestScriptErrors(t *testing.T) {
	b := newScriptBox(t)
	b.want("text('before')\n\nthrow new Error('broke')", "before\n", "Error: broke (line 3)", "exit 1]")
	b.want("text('never'\n", "SyntaxError", "at end of script", "exit 1]")
	b.want("text('never');\nconst n = ;", "SyntaxError", "(line 2)")
	b.want("await tools.job.list()", "tools.job.list does not exist. Closest: tools.job")
	b.want(`await dyna.pr.create({})`, "dyna.pr.create does not exist. Closest: ", "ALL_TOOLS")
	b.want(`await dyna.sesion.list({})`, "dyna.sesion does not exist. Closest: ")
	b.want(`await dyna.pr.open({ titel: "x" })`, "dyna.pr.open: ", `unknown field "titel"`, "title: string")
	b.want(`await dyna.pr.open({ title: 5 })`, "title must be string, not number")
	b.want(`await tools.bash("ls")`, "tools.bash takes one object", "command: string")
	b.want(`await tools.bash({ comand: "ls" })`, "tools.bash: ", "command")
	b.want(`try { await tools.read({ path: "missing" }) } catch (e) { text("caught", e) }`, "caught Error: tools.read: ", "exit 0]")
	b.want(`await clock.sleep(1e12)`, "12 hours at most")
	b.refused = "only root may do that"
	b.want(`await dyna.session.close({ session: "x" })`, "dyna.session.close: only root may do that")
}

func TestScriptStore(t *testing.T) {
	b := newScriptBox(t)
	b.want(`store("seen", { ids: [1, 2] }); store("gone", 1); store("gone", undefined); text(load("seen").ids.length)`, "2\n")
	// Another box start reads the same file.
	b.exec.Script = (&codemodeTool{files: b.exec.Bind, jobs: b.jobs, storePath: filepath.Join(b.dir, "state", "store.json"), socket: func(contract.TurnID, string, string) (*compute.SessionCallSocket, error) {
		return &compute.SessionCallSocket{Socket: "/nowhere", Seal: func() contract.TurnID { return "" }, Close: func() {}}, nil
	}}).Call
	b.want(`text(load("seen"), load("gone"))`, `{"ids":[1,2]} undefined`)
	b.want(`try { store("big", "x".repeat(300000)) } catch (e) { text(e) } text(load("big"))`, "store keeps 262144 characters", "undefined")
}

func TestScriptMovesToTheBackground(t *testing.T) {
	b := newScriptBox(t)
	b.limit <- time.Time{}
	text, result := b.run("await tools.bash({ command: 'while [ ! -e go ]; do sleep 0.05; done' }); text('end')")
	if result.IsError || !strings.Contains(text, "Dyna will wake you") {
		t.Error(text)
	}
	if err := os.WriteFile(filepath.Join(b.dir, "go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if end := <-b.ended; !strings.HasSuffix(end.Tail, "end\n") || end.Description != "Test script" || end.End.Code != 0 {
		t.Fatalf("%+v", end)
	}
}

func TestMessageEndsTheWaitForASleepingScript(t *testing.T) {
	b := newScriptBox(t)
	go func() {
		for {
			if running, _ := b.jobs.Running(); len(running) > 0 {
				time.Sleep(50 * time.Millisecond)
				b.jobs.StepAside(contract.Interrupt{Kind: contract.InterruptOwner})
				return
			}
		}
	}()
	b.want(`await clock.sleep(1000); text("slept")`, "The owner sent you a message, so this moved to the background")
	if end := <-b.ended; !strings.Contains(end.Tail, "slept") {
		t.Fatalf("%+v", end)
	}
}

func TestNotify(t *testing.T) {
	b := newScriptBox(t)
	// The first ends the call's wait. The rest are messages, and those that come soon after one arrive together.
	b.want(`notify("look"); await clock.sleep(300); notify("one"); await clock.sleep(100); notify("two"); notify("three"); await clock.sleep(100)`, "look", "Dyna will wake you")
	<-b.ended
	if got := strings.Join(b.notes, "|"); got != "one|two\nthree" {
		t.Fatal(got)
	}
}

// The script prints nothing of the job, and its answer still says that the job ended, so the job's own end wakes nobody.
func TestScriptBringsTheEndOfTheJobItWaitedFor(t *testing.T) {
	b := newScriptBox(t)
	b.limit <- time.Time{}
	b.run("await tools.bash({ command: 'while [ ! -e go ]; do sleep 0.05; done' })")
	running, _ := b.jobs.Running()
	time.AfterFunc(100*time.Millisecond, func() { _ = os.WriteFile(filepath.Join(b.dir, "go"), nil, 0o600) })
	text, result := b.run(fmt.Sprintf("await tools.job({ action: 'output', job: %q })", running[0]))
	if !strings.Contains(text, fmt.Sprintf("[job %s: exit 0]", running[0])) || !strings.Contains(string(result.Details), `"wake_skipped":true`) {
		t.Fatalf("%s %s", text, result.Details)
	}
	if end := <-b.ended; end.Job != running[0] || !end.Silent {
		t.Fatalf("%+v", end)
	}
}

func TestStoppedScriptStopsItsCommand(t *testing.T) {
	b := newScriptBox(t)
	b.limit <- time.Time{}
	b.run(`await tools.bash({ command: "touch started; trap 'touch stopped; exit' TERM; while true; do sleep 0.05; done" })`)
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(b.dir, name)); return err == nil }
	for !exists("started") {
		time.Sleep(10 * time.Millisecond)
	}
	running, _ := b.jobs.Running()
	answer, err := b.jobs.Job(t.Context(), shell.JobCall{Action: "stop", Job: running[0]})
	if err != nil || answer.(shell.Result).Status != "stopped" {
		t.Fatalf("%+v %v", answer, err)
	}
	for !exists("stopped") {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScriptOutputAndImages(t *testing.T) {
	b := newScriptBox(t)
	b.want(`for (let i = 0; i < 5000; i++) text("line", i)`, "line 4999", "Output cut to the last")
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	_, result := b.run(`image({ type: "image", data: "` + png + `", mimeType: "image/png" }); image("data:image/png;base64,` + png + `")`)
	if len(result.Content) != 3 || result.Content[1].Type != "image" || result.Content[2].MimeType != "image/png" {
		t.Fatalf("%+v", result.Content)
	}
	text, result := b.run("image('data:image/png;base64," + png + "'); text('before'); throw new Error('broke')")
	if !result.IsError || len(result.Content) != 2 || result.Content[1].Type != "image" || !strings.Contains(text, "before\nError: broke") {
		t.Fatalf("%+v", result)
	}
	b.want("image('nothing.png')", "[image not shown: ")
}

// Every action has one name, no name is also a group, and an agent finds it in ALL_TOOLS.
func TestScriptFunctionNames(t *testing.T) {
	functions := dynaFunctions()
	if want := len(tools.AgentActions()) + len(tools.BoxActions()); len(functions) != want {
		t.Fatalf("%d functions, want %d", len(functions), want)
	}
	seen := map[string]bool{}
	for _, f := range functions {
		if seen[f.Name] {
			t.Errorf("%s twice", f.Name)
		}
		seen[f.Name] = true
		for _, other := range functions {
			if strings.HasPrefix(other.Name, f.Name+".") {
				t.Errorf("%s is a function and a group", f.Name)
			}
		}
	}
	b := newScriptBox(t)
	b.want(`text(ALL_TOOLS.find(t => t.name === "dyna.session.set_profile"))`, "profile")
	b.want(`text(ALL_TOOLS.filter(t => !t.returns).map(t => t.name))`, "[]\n")
	b.want(`text(ALL_TOOLS.find(t => t.name === "dyna.session.list").returns)`, "{ sessions: { ", "steps?: object[]")
}

// Every action says what it returns, taken from the Go type of its method's answer, and none is long.
func TestScriptFunctionsSayWhatTheyReturn(t *testing.T) {
	for _, row := range tools.Methods() {
		if row.AgentVisible() && contract.ResponseTypes[row.Method] == nil {
			t.Errorf("%s has no answer type", row.Method)
		}
	}
	for _, f := range slices.Concat(dynaFunctions(), workspaceFunctions(stuckFiles{}, contract.ToolScope{}), agentDynaFunctions(), workspaceFunctions(stuckFiles{}, contract.ToolScope{Tools: contract.AgentTools})) {
		if f.Returns == "" || len(f.Returns) > 1000 {
			t.Errorf("%s returns %q", f.Name, f.Returns)
		}
	}
	for schema, want := range map[string]string{
		``: "unknown",
		`{"type":"object","properties":{"a":{"type":"array","items":{"type":"object","properties":{"b":{"type":"object","properties":{"c":{"type":"string"}}}}}}}}`: "b?:",
	} {
		if got := schemaAnswer(json.RawMessage(schema)); !strings.Contains(got, want) || strings.Contains(got, "c?") {
			t.Errorf("%s: %s", schema, got)
		}
	}
}

// An image that read returns is the block that ALL_TOOLS describes, and image() shows it.
func TestScriptReadsAnImage(t *testing.T) {
	b := newScriptBox(t)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.dir, "a.png"), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	b.want(`const a = await tools.read({ path: "a.png" }); text(typeof a, a.type, typeof a.data, a.mimeType)`, "object image string image/")
}

// With codemode on, exec stands where bash and job were, and a box too old to have it says what to do.
func TestCodemodeToolList(t *testing.T) {
	old := compute.New(shell.New(shell.Config{After: time.After}))
	list := sessionTools(old.Bind(contract.ToolScope{Dir: t.TempDir()}), nil, true)
	if got := strings.Join(compute.Names(list), " "); got != "read write edit exec todo" {
		t.Fatal(got)
	}
	if words := len(strings.Fields(list[3].Description)); words > 200 {
		t.Errorf("exec's description has %d words", words)
	}
	if result := list[3].Run(t.Context(), contract.ToolRequest{Turn: "t", Call: "c", Tool: "exec", Args: json.RawMessage(`{"code":"1"}`)}); result.Error != oldBox {
		t.Fatalf("%+v", result)
	}
}

type stuckFiles struct{}

func (stuckFiles) Call(ctx context.Context, _ contract.ToolRequest) contract.ToolResult {
	<-ctx.Done()
	return contract.ToolResult{Error: ctx.Err().Error()}
}

// A script that only waits says nothing. One stuck in a call is reported like any job, from the time the call began.
func TestOnlyAStuckScriptIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var reports []int
		jobs := shell.New(shell.Config{After: time.After, Report: func(contract.ShellJobEndedRequest) error { return nil }, Running: func(r contract.ShellJobRunningRequest) error {
			mu.Lock()
			defer mu.Unlock()
			reports = append(reports, r.RanMinutes)
			return nil
		}})
		dir := t.TempDir()
		tool := &codemodeTool{files: func(contract.ToolScope) compute.Dispatcher { return stuckFiles{} }, jobs: jobs, storePath: filepath.Join(dir, "store.json"), socket: func(contract.TurnID, string, string) (*compute.SessionCallSocket, error) {
			return &compute.SessionCallSocket{Socket: "/nowhere", Seal: func() contract.TurnID { return "" }, Close: func() {}}, nil
		}}
		args, _ := json.Marshal(map[string]string{"code": `for (let i = 0; i < 6; i++) { await clock.sleep(30 * 60_000); await tools.job({ action: "list" }) } await tools.read({ path: "stuck" })`})
		if result := tool.Call(t.Context(), contract.ToolScope{Dir: dir}, contract.ToolRequest{Turn: "t", Call: "c", Root: "c", Tool: "exec", Args: args}); result.Error != "" {
			t.Fatal(result.Error)
		}
		time.Sleep(178 * time.Minute)
		synctest.Wait()
		mu.Lock()
		if len(reports) != 0 {
			t.Fatalf("reported while it slept: %v", reports)
		}
		mu.Unlock()
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(reports) != 2 || reports[0] < 185 || reports[0] > 187 || reports[1] < 195 {
			t.Fatalf("reports at %v", reports)
		}
		jobs.Close()
	})
}
