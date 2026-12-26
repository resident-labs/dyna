package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func newAgentScriptBox(t *testing.T) *scriptBox {
	b := newScriptBox(t)
	b.scope = contract.ToolScope{Dir: t.TempDir(), Worker: true, Tools: contract.AgentTools, Agent: "agent_1"}
	return b
}

// A workflow agent's script calls its files, its shell, what Dyna lets it read and a post to its parent, all in its own
// folder and on its own socket. What makes no sense for it isn't there.
func TestAgentScriptRights(t *testing.T) {
	b := newAgentScriptBox(t)
	b.want(`text(ALL_TOOLS.filter(t => t.name.startsWith("tools.")).map(t => t.name.slice(6)))`, `["read","write","edit","bash","grep","find","ls"]`)
	b.want(`text(typeof notify, typeof store, typeof load, "job" in tools)`, "undefined undefined undefined false")
	b.want(`text(Object.keys(ALL_TOOLS.find(t => t.name === "tools.bash")), ALL_TOOLS.find(t => t.name === "tools.bash").arguments.includes("host"))`, "false")
	b.want(`
await tools.write({ path: "a.txt", content: "needle" })
const { output, exit_code } = await tools.bash({ command: 'cat a.txt; echo " $PATH" | cut -d: -f1; exit 3' })
text(output, exit_code, await tools.ls({}))`, "needle /shims\n 3 a.txt\n[exit 0]")
	if _, err := os.Stat(filepath.Join(b.scope.Dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	b.want(`text((await dyna.session.list({})).sessions.length)`, "2")
	b.want(`text(await dyna.post({ text: "halfway", paths: ["a.txt"] }))`, "{}")
	if post := b.bodies["/v1/agent.post"]; !strings.Contains(post, `"id":"agent_1"`) || !strings.Contains(post, "halfway") || b.bodies["/v1/post"] != "" {
		t.Fatalf("posted %s", post)
	}
	b.want(`await dyna.post({ text: "hi", mentions: ["root"] })`, `unknown field "mentions"`, "[exit 1]")
	b.want(`await dyna.pr.open({})`, "dyna.pr.open does not exist")

	// The socket lets every listed function through, and refuses every other one.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prefix, err := b.exec.AgentShell(ctx, "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	_, path, _ := strings.Cut(prefix, "DYNA_SOCKET='")
	path, _, _ = strings.Cut(path, "'")
	engine := NewClient(path)
	listed := map[string]bool{}
	for _, f := range agentDynaFunctions() {
		listed[f.Name] = true
	}
	for _, f := range dynaFunctions() {
		if f.method == "" || f.Name == "dyna.post" {
			continue
		}
		_, err := engine.post(ctx, f.method, []byte("{}"))
		var refused apiError
		if forbidden := errors.As(err, &refused) && refused.code == contract.ErrForbidden; forbidden == listed[f.Name] {
			t.Errorf("%s: listed %v, refused %v", f.Name, listed[f.Name], forbidden)
		}
	}
	if listed["dyna.computer.click"] || !listed["dyna.web"] {
		t.Error("wrong functions")
	}

	// Without bash in the grant there is no exec.
	reader := b.scope
	reader.Tools = contract.AgentReadOnlyTools
	if result := b.call(t.Context(), reader, `text(1)`); !strings.HasPrefix(result.Error, compute.UnknownTool) {
		t.Fatalf("%+v", result)
	}
}

// A function refuses an argument it doesn't take and says what it does take, before it does anything. A command meant for
// another host or folder must not run here.
func TestScriptRefusesUnknownArguments(t *testing.T) {
	b := newAgentScriptBox(t)
	for _, field := range []string{"host", "cwd"} {
		b.want(`await tools.bash({ command: "touch ran", `+field+`: "local" })`, `tools.bash: unknown field "`+field+`". It takes {`, "command: string", "timeout?", "[exit 1]")
	}
	for _, call := range []string{`read({ path: "a" `, `write({ path: "ran", content: "" `, `edit({ path: "a", edits: [{ oldText: "a", newText: "b" }] `, `grep({ pattern: "a" `, `find({ pattern: "a" `, `ls({ path: "." `} {
		b.want("await tools."+call+`, elsewhere: true })`, `unknown field "elsewhere". It takes {`, "[exit 1]")
	}
	if _, err := os.Stat(filepath.Join(b.scope.Dir, "ran")); err == nil {
		t.Fatal("a refused call ran")
	}
	// Edit still takes the other shape models send.
	b.want(`await tools.write({ path: "a", content: "one" }); await tools.edit({ path: "a", oldText: "one", newText: "two" }); text(await tools.read({ path: "a" }))`, "two\n[exit 0]")

	// A session's bash does take both.
	b.scope = contract.ToolScope{Dir: b.dir}
	b.want(`text((await tools.bash({ command: "pwd", cwd: "/", description: "Where" })).output)`, "/\n")
	b.want(`await tools.job({ action: "list", elsewhere: true })`, `unknown field "elsewhere"`)
}

// Nothing wakes a workflow agent, so its script ends inside its call, however long it takes, and leaves no job.
func TestAgentScriptRunsToItsEnd(t *testing.T) {
	b := newAgentScriptBox(t)
	b.limit <- time.Time{} // a session's script would move to the background now
	b.want(`await clock.sleep(200); text((await tools.bash({ command: "sleep 0.2; echo late" })).output)`, "late\n[exit 0]")
	b.want(`await clock.sleep(11 * 60_000)`, "10 minutes at most", "[exit 1]")
	b.want(`text((await tools.bash({ command: "sleep 30", timeout: 0.5 })).status)`, "stopped after its 1 s timeout")
	if jobs, _ := b.jobs.Running(); len(jobs) != 0 {
		t.Fatalf("left %v", jobs)
	}
}

// Stopping the agent ends its script and the commands in it before the call returns, even one that ignores SIGTERM.
func TestStoppedAgentStopsItsScript(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		stopScript(t, ctx, stop)
	})
	t.Run("out of time", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stopScript(t, ctx, func() { <-ctx.Done() })
	})
}

func stopScript(t *testing.T, ctx context.Context, stop func()) {
	b := newAgentScriptBox(t)
	done := make(chan contract.ToolResult, 1)
	go func() {
		done <- b.call(ctx, b.scope, `await Promise.all([clock.sleep(60_000), tools.bash({ command: "trap '' TERM; while true; do echo x >> beat; sleep 0.02; done" })])`)
	}()
	beat := filepath.Join(b.scope.Dir, "beat")
	size := func() int64 {
		info, err := os.Stat(beat)
		if err != nil {
			return 0
		}
		return info.Size()
	}
	for size() == 0 {
		if ctx.Err() != nil {
			t.Fatal("the command did not start in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	select {
	case result := <-done:
		if !strings.Contains(result.Error, "stopped") {
			t.Fatalf("%+v", result)
		}
	case <-time.After(4 * time.Second): // an agent has five to settle
		t.Fatal("the script went on")
	}
	at := size()
	time.Sleep(150 * time.Millisecond)
	if size() != at {
		t.Fatal("the command went on")
	}
}

// A call that ignores its end, such as a read of a pipe nobody writes to, doesn't hold up a stopped agent.
func TestStoppedAgentLeavesABlockedReadBehind(t *testing.T) {
	b := newAgentScriptBox(t)
	pipe := filepath.Join(b.scope.Dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan contract.ToolResult, 1)
	go func() {
		done <- b.call(ctx, b.scope, `const read = tools.read({ path: "pipe" }); await tools.write({ path: "reading", content: "" }); await read`)
	}()
	for {
		if _, err := os.Stat(filepath.Join(b.scope.Dir, "reading")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // the read has opened the pipe
	stop()
	select {
	case result := <-done:
		if !strings.Contains(result.Error, "stopped") {
			t.Errorf("%+v", result)
		}
	case <-time.After(4 * time.Second):
		t.Error("the read held up the stop")
	}
	// Let the read end.
	if release, err := os.OpenFile(pipe, os.O_RDWR, 0); err == nil {
		_ = release.Close()
	}
}

// The tool and the prompt change together, for a turn that has bash and whose profile and box have codemode.
func TestAgentToolsFollowTheTurn(t *testing.T) {
	core := "Intro\n\n# Tools and files\n\nWhen you have bash, use it.\n\nExchange files with the room in x."
	for _, tc := range []struct {
		on    bool
		grant []string
		want  string
	}{
		{true, contract.AgentTools, "read write edit exec grep find ls"},
		{false, contract.AgentTools, "read write edit bash grep find ls"},
		{true, contract.AgentReadOnlyTools, "read grep find ls"},
	} {
		turn := contract.AgentTurn{Tools: tc.grant, Instructions: "Yours.", Profile: contract.WorkflowProfile{Codemode: tc.on}}
		exec := strings.Contains(tc.want, "exec")
		if got := strings.Join(compute.Names(agentWorkspace(stuckFiles{}, turn)), " "); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
		text := agentInstructions(core, turn)
		if strings.Contains(text, "write, edit and exec") != exec || strings.Contains(text, "When you have bash") == exec || !strings.HasSuffix(text, "in x.\n\nYours.") {
			t.Errorf("exec %v: %s", exec, text)
		}
	}
}

// A workflow agent in the box, on PiG's own file tools, has exec in place of bash too.
func TestAnInBoxAgentRunsAScript(t *testing.T) {
	b := newAgentScriptBox(t)
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "exec", Input: `{"code":"text((await tools.bash({ command: 'pwd' })).output)"}`}},
		[]pigtest.Block{{Text: "done"}},
	)
	agentDir := pigtest.AgentDir(t, model, `{}`)
	var models ModelsConfig
	data, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil || json.Unmarshal(data, &models) != nil {
		t.Fatal("no models", err)
	}
	sessions := filepath.Join(agentDir, "sessions")
	engine := newAgentRecorder()
	agents := NewAgents(t.Context(), AgentsConfig{Engine: engine, Transcript: NewTranscript(&transcriptEngine{}, sessions), Sessions: sessions,
		Open: func(ctx context.Context, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
			return openAgent(ctx, agentBox{AgentDir: agentDir, Workdir: b.scope.Dir, Core: "core", Workspace: b.exec.Bind(b.scope)}, models, turn, dir, schema, toolCall)
		}})
	turn := workflowTurn("agent_1", "where are you?")
	turn.Profile.Codemode = true
	agents.Turn(turn)
	if ended := engine.wait(t); ended.Final != "done" || ended.ToolCalls != 1 {
		t.Fatalf("%+v", ended)
	}
	requests := model.Requests()
	offered := requestTools(t, requests[0])
	if !slices.Contains(offered, "exec") || slices.Contains(offered, "bash") {
		t.Fatalf("offered %v", offered)
	}
	if got := requests[1].AllText(); !strings.Contains(got, b.scope.Dir) {
		t.Fatal(got)
	}
}
