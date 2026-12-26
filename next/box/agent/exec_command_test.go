package agent

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

// awkward is text that breaks inside a JavaScript string: backticks, ${…}, quotes, backslashes and a Python heredoc.
const awkward = "echo \"it's \\\"${HOME}\\\" \\\\ `echo $((1 + 1))`\"\n" +
	"python3 - <<'E'\nprint(1 + 1, '\\\\', \"`tick` ${x}\")\nE\n" +
	"cat <<'E'\n${HOME} `x` \\n \\\\ \"'\nE"

// send makes an exec call as a harness does, through the MCP server that checks its arguments.
func (b *scriptBox) send(agent bool, args map[string]any) (string, bool) {
	b.t.Helper()
	return sendTo(b.t, b.exec.Bind(b.scope), agent, args)
}

func sendTo(t *testing.T, box compute.Dispatcher, agent bool, args map[string]any) (string, bool) {
	t.Helper()
	server := sandboxmcp.New([]compute.Tool{execTool(box, agent)}, func() contract.TurnID { return "turn_1" })
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest("POST", "/", strings.NewReader(string(body))))
	var reply struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &reply); err != nil || len(reply.Result.Content) != 1 {
		t.Fatalf("%v: %s", err, answer.Body)
	}
	return reply.Result.Content[0].Text, reply.Result.IsError
}

func (b *scriptBox) forAgent(agent bool) *scriptBox {
	if agent {
		b.scope = contract.ToolScope{Dir: b.t.TempDir(), Worker: true, Tools: contract.AgentTools, Agent: "agent_1"}
	}
	return b
}

// A command reaches the shell byte for byte, for a session, a workflow agent and another machine.
func TestExecRunsACommandAsWritten(t *testing.T) {
	for _, agent := range []bool{false, true} {
		b := newScriptBox(t).forAgent(agent)
		// Bash itself says what text it was given. An agent's has its own setup ahead of it.
		command := "printf %s \"$BASH_EXECUTION_STRING\" > got\n" + awkward
		text, failed := b.send(agent, map[string]any{"command": command, "title": "Odd text", "toolSummary": "from Antigravity"})
		got, err := os.ReadFile(filepath.Join(b.scope.Dir, "got"))
		if err != nil || failed || string(got) != command && !(agent && strings.HasSuffix(string(got), "\n"+command)) {
			t.Fatalf("agent %v: %v, bash got\n%s\nand said %s", agent, err, got, text)
		}
		home := os.Getenv("HOME")
		for _, line := range []string{"it's \"" + home + "\" \\ 2\n", "2 \\ `tick` ${x}\n", "${HOME} `x` \\n \\\\ \"'\n", "exit 0]"} {
			if !strings.Contains(text, line) {
				t.Errorf("agent %v: %q is not in\n%s", agent, line, text)
			}
		}
	}
	b := newScriptBox(t)
	text, failed := b.send(false, map[string]any{"command": awkward, "host": "desktop", "cwd": "src", "timeout": 5, "title": "Elsewhere"})
	if failed || !strings.Contains(text, "from desktop") || b.hosted.Command != awkward || b.hosted.Cwd != "src" || b.hosted.Timeout != 5 || b.hosted.Description != "Elsewhere" {
		t.Fatalf("%s: %+v", text, b.hosted)
	}
}

// A session's command is its bash call: the same folder, socket, exit code and jobs.
func TestExecCommandIsASessionsBash(t *testing.T) {
	b := newScriptBox(t)
	if err := os.Mkdir(filepath.Join(b.dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if text, failed := b.send(false, map[string]any{"cmd": "basename $PWD; test -S $DYNA_SOCKET && echo socket; exit 3", "cwd": "sub"}); failed || !strings.HasPrefix(text, "sub\nsocket\n") || !strings.Contains(text, "exit 3") {
		t.Fatalf("%v %s", failed, text)
	}
	b.limit <- time.Now()
	if text, failed := b.send(false, map[string]any{"command": "echo on; sleep 60", "title": "Long wait"}); failed || !strings.Contains(text, "background") {
		t.Fatalf("%v %s", failed, text)
	}
	b.want(`
const { jobs } = await tools.job({ action: "status" })
const j = jobs.find(j => j.description === "Long wait")
text(j.command, (await tools.job({ action: "kill", id: j.job })).running)`, "echo on; sleep 60 false")
}

// A workflow agent's command ends inside its call, with its shims, and leaves no job.
func TestExecCommandOfAnAgentRunsToItsEnd(t *testing.T) {
	b := newAgentScriptBox(t)
	b.limit <- time.Now()
	if text, failed := b.send(true, map[string]any{"command": "echo $PATH | cut -d: -f1; pwd; sleep 0.2; echo end; exit 3"}); failed || text != "/shims\n"+b.scope.Dir+"\nend\n[exit 3]" {
		t.Fatalf("%v %q", failed, text)
	}
	if text, failed := b.send(true, map[string]any{"command": "sleep 60", "timeout": 1}); failed || !strings.Contains(text, "timeout") {
		t.Fatalf("%v %s", failed, text)
	}
	if text, failed := b.send(true, map[string]any{"command": "touch ran", "host": "desktop"}); !failed || !strings.Contains(text, "takes no host") {
		t.Fatalf("%v %s", failed, text)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if result := b.exec.Call(ctx, b.scope, contract.ToolRequest{Turn: "turn_1", Call: "c", Root: "c", Tool: "exec", Args: json.RawMessage(`{"command":"sleep 60; touch ran"}`)}); !strings.Contains(result.Error, "stopped") || time.Since(started) > 10*time.Second {
		t.Fatalf("%+v after %s", result, time.Since(started))
	}
	if _, err := os.Stat(filepath.Join(b.scope.Dir, "ran")); err == nil {
		t.Fatal("a refused or stopped command ran")
	}
}

func TestExecRefusesWhatItCannotRun(t *testing.T) {
	b := newScriptBox(t)
	for want, args := range map[string]map[string]any{
		"give command or code, not both":      {"command": "touch ran", "code": "text(1)"},
		"give command, which runs shell text": {"title": "Nothing"},
		"give command or cmd, not both":       {"command": "touch ran", "cmd": "touch ran"},
		"belong to command":                   {"code": "text(1)", "cwd": "sub"},
		`unknown field "workdir"`:             {"command": "touch ran", "workdir": "/elsewhere"},
		"contains a NUL byte":                 {"command": "touch ran; echo a\x00b"},
	} {
		if text, failed := b.send(false, args); !failed || !strings.Contains(text, want) {
			t.Errorf("%v: %v %s", args, failed, text)
		}
	}
	if _, err := os.Stat(filepath.Join(b.dir, "ran")); err == nil {
		t.Fatal("a refused call ran")
	}
}

// Some models fill in every field, so a blank one is one not given.
func TestExecTakesABlankFieldAsNone(t *testing.T) {
	for _, agent := range []bool{false, true} {
		b := newScriptBox(t).forAgent(agent)
		for _, box := range []compute.Dispatcher{b.exec.Bind(b.scope), olderBox{b.exec.Bind(b.scope)}} {
			for want, args := range map[string]map[string]any{
				"script ran":  {"command": " \n", "code": `text("script ran")`, "host": "", "cwd": "", "timeout": 0},
				"command ran": {"command": "echo command ran", "code": " \n", "host": "", "cwd": "", "timeout": 0},
			} {
				if text, failed := sendTo(t, box, agent, args); failed || !strings.HasPrefix(text, want+"\n") {
					t.Errorf("agent %v, %T: %v %s", agent, box, failed, text)
				}
			}
		}
	}
}

// Only a script that stops parsing after a template string began gets the hint, and it keeps the parser's message.
func TestScriptThatEndsItsStringEarly(t *testing.T) {
	b := newScriptBox(t)
	const hint = "give exec `command` instead of `code`"
	b.want("const a = 1\nawait tools.bash({ command: `echo `date` now` })", "SyntaxError", "(line 2)", hint, "exit 1]")
	b.want("await tools.bash({ command: `echo ${A:-b}` })", "SyntaxError", hint)
	for _, code := range []string{"const a = ;", "const a = ;\ntext(`fine`)"} {
		if text, _ := b.run(code); !strings.Contains(text, "SyntaxError") || strings.Contains(text, hint) {
			t.Errorf("%s: %s", code, text)
		}
	}
}

// A script may use the names models often write for real fields. Both at once, and any other name, is refused.
func TestScriptTakesOtherNames(t *testing.T) {
	b := newScriptBox(t)
	b.want(`text((await tools.bash({ cmd: "echo ok" })).output)`, "ok\n")
	b.want(`await tools.bash({ cmd: "touch ran", command: "touch ran" })`, "tools.bash: give command or cmd, not both")
	for _, mention := range []string{`"root"`, `["root"]`} {
		b.want(`await dyna.post({ message: "hi", mention: `+mention+` })`, "[job ", "exit 0]")
		if post := b.bodies["/v1/post"]; !strings.Contains(post, `"mentions":["root"]`) || !strings.Contains(post, `"text":"hi"`) {
			t.Fatal(post)
		}
	}
	b.want(`await dyna.post({ text: "hi", message: "hi" })`, "give text or message, not both")
	b.want(`await dyna.post({ text: "hi", to: "root" })`, `unknown field "to"`)
	b.want(`await tools.job({ action: "read", id: "job_none" })`, "job_none")
	b.want(`await tools.job({ action: "start", command: "ls" })`, "Give the command to exec as `command`")
	b.want(`text(ALL_TOOLS.filter(t => /^(tools\.|dyna\.post$)/.test(t.name) && /\b(cmd|mention|message|id)\??:/.test(t.arguments)).length)`, "0\n")
}

// olderBox runs scripts but no commands, as a box does that started before exec took one.
type olderBox struct{ compute.Dispatcher }

func (o olderBox) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	var args struct{ Code string }
	if json.Unmarshal(req.Args, &args) != nil || args.Code == "" {
		return contract.ToolResult{Error: "code is required (fields: code, title)"}
	}
	return o.Dispatcher.Call(ctx, req)
}

func TestExecCommandInAnOlderBox(t *testing.T) {
	for _, agent := range []bool{false, true} {
		b := newScriptBox(t).forAgent(agent)
		older := olderBox{b.exec.Bind(b.scope)}
		text, failed := sendTo(t, older, agent, map[string]any{"command": awkward + "\nexit 3", "title": "Odd text"})
		if failed || !strings.Contains(text, "${HOME} `x` \\n \\\\ \"'") || !strings.Contains(text, "exit 3]") {
			t.Fatalf("agent %v: %v %s", agent, failed, text)
		}
		if err := os.Mkdir(filepath.Join(b.scope.Dir, "it's"), 0755); err != nil {
			t.Fatal(err)
		}
		if text, failed := sendTo(t, older, agent, map[string]any{"cmd": "basename \"$PWD\"", "cwd": "it's"}); failed || !strings.HasPrefix(text, "it's\n") {
			t.Errorf("agent %v, in a folder: %v %s", agent, failed, text)
		}
		// Names in another case mean the same, as everywhere else.
		text, failed = sendTo(t, older, agent, map[string]any{"Command": "touch here; sleep 60", "Cwd": "it's", "Timeout": 1})
		if _, err := os.Stat(filepath.Join(b.scope.Dir, "it's", "here")); failed || err != nil || !strings.Contains(text, "timeout") {
			t.Errorf("agent %v, other case: %v %v %s", agent, err, failed, text)
		}
		text, failed = sendTo(t, older, agent, map[string]any{"Command": "touch ran", "Host": "desktop", "Cwd": "src", "title": "Elsewhere"})
		if agent != failed || !agent && (!strings.Contains(text, "from desktop") || b.hosted.Command != "touch ran" || b.hosted.Cwd != "src" || b.hosted.Description != "Elsewhere") {
			t.Errorf("agent %v, on a host: %v %s %+v", agent, failed, text, b.hosted)
		}
		// It would ignore these fields and run the rest.
		for _, args := range []map[string]any{
			{"command": "touch ran", "workdir": "/elsewhere"},
			{"command": "touch ran", "cmd": "true"},
			{"command": "true", "code": `await tools.bash({ command: "touch ran" })`},
			{"code": `await tools.bash({ command: "touch ran" })`, "host": "desktop"},
		} {
			if text, failed := sendTo(t, older, agent, args); !failed {
				t.Errorf("agent %v: %v was accepted: %s", agent, args, text)
			}
		}
		if _, err := os.Stat(filepath.Join(b.scope.Dir, "ran")); err == nil {
			t.Errorf("agent %v: a refused call ran", agent)
		}
	}
}
