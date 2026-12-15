package mcpfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Re-exec the test binary as a CLI so the Bash-to-Go contract is exercised
// with real argv, stdin, stdout and exit status. No MCP server is involved.
func TestMain(m *testing.M) {
	if len(os.Args) < 2 || os.Args[1] != "driver" {
		os.Exit(m.Run())
	}
	var err error
	switch os.Args[2] {
	case "invoke":
		var call Invocation
		call, err = ParseInvoke(os.Args[3:], os.Stdin)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(call)
		}
	case "search":
		err = Search(os.Args[3:], os.Stdout)
	default:
		err = errors.New("unknown operation")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func driver(t *testing.T) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{exe, "driver"}
}

func scriptFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mounted tool's script")
	if err := os.WriteFile(path, data, 0555); err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, path string, exit int, stdin string, args ...string) string {
	t.Helper()
	// Start the shell outside FUSE. During fork/exec the test process may
	// otherwise be unable to service its own mount on a one-CPU guest.
	cmd := exec.CommandContext(t.Context(), "/bin/bash", append([]string{"-c", `exec "$@"`, "bash", path}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
		t.Fatalf("%s %q: want status %d, got %v: %s", path, args, exit, err, out)
	}
	return string(out)
}

func call(t *testing.T, path, stdin string, args ...string) Invocation {
	t.Helper()
	data := run(t, path, 0, stdin, args...)
	var call Invocation
	if err := json.Unmarshal([]byte(data), &call); err != nil {
		t.Fatalf("driver returned %q: %v", data, err)
	}
	return call
}

func TestToolScript(t *testing.T) {
	tool := Tool{Name: "find", Description: "Search a directory", InputSchema: json.RawMessage(`{
   "type":"object", "required":["tag"], "additionalProperties":false,
   "properties":{
    "tag":{"type":"string","description":"A label","enum":["007","abc"],"default":"007","examples":["abc"]},
    "limit":{"type":"integer"}, "ratio":{"type":"number"}, "on":{"type":"boolean"},
    "list":{"type":"array"}, "obj":{"type":"object"}, "pretty":{"type":"boolean"},
    "help":{"type":"string"}, "maybe":{"type":["null","string"]}, "extra":{},
    "choice":{"anyOf":[{"type":"boolean"},{"type":"null"}]}, "mode":{"enum":["1","2"]}
   }
  }`), OutputSchema: json.RawMessage(`{"type":"array"}`)}
	// An unusable driver proves that --help never dispatches.
	help := run(t, scriptFile(t, toolScript("/does/not/exist", "docs", "bind-1", tool)), 0, "", "--help")
	for _, text := range []string{"Search a directory", "--tag string (required)", "A label", `enum: ["007","abc"]`, `default: "007"`, `examples: ["abc"]`, "--on boolean", "OUTPUT SCHEMA"} {
		if !strings.Contains(help, text) {
			t.Errorf("missing %q in %s", text, help)
		}
	}
	path := scriptFile(t, toolScript(command(driver(t)), "docs", "bind-1", tool))
	tests := []struct {
		args        []string
		stdin, want string
		pretty      bool
	}{
		{[]string{"--pretty", "--tag", "007", "--limit=9007199254740993", "--ratio", "-1.25", "--on", "--list", "[1,2]", "--obj={\"x\":1}", "--maybe=null", "--choice", "--mode=1"}, "", `{"choice":true,"limit":9007199254740993,"list":[1,2],"maybe":null,"mode":"1","obj":{"x":1},"on":true,"ratio":-1.25,"tag":"007"}`, true},
		{[]string{"--pretty=false", "--on=false", "--tag=--literal", "--extra=12"}, "", `{"extra":12,"on":false,"tag":"--literal"}`, false},
		{[]string{"--pretty", "true", "--", "--pretty=false", "--help=topic"}, "", `{"help":"topic","pretty":false}`, true},
		{[]string{"--pretty", "false", `{"tag":"hi"}`}, "", `{"tag":"hi"}`, false},
		{nil, " {\n\"tag\": \"abc\" }\n", `{"tag":"abc"}`, false},
		{[]string{"-", "--pretty"}, `{"on":false}`, `{"on":false}`, true},
		{[]string{"--tag", "a\nb 'c'", "--extra=not-json"}, "", `{"extra":"not-json","tag":"a\nb 'c'"}`, false},
	}
	for _, tt := range tests {
		got := call(t, path, tt.stdin, tt.args...)
		if got.Tool != "find" || got.Server != "docs" || got.Pretty != tt.pretty || string(got.Arguments) != tt.want {
			t.Errorf("%q: got %+v %s, want %s pretty=%v", tt.args, got, got.Arguments, tt.want, tt.pretty)
		}
	}
	for _, args := range [][]string{nil, {"-"}, {"[]"}, {"null"}, {"{}", "{}"}, {"--tag", "x", "{}"}, {"{}", "--on"}, {"--tag"}, {"--tag", "--on"}, {"--limit=1.5"}, {"--obj=[]"}, {"--list={}"}, {"--on=1"}, {"--tag=x", "--tag=y"}, {"--pretty=y"}, {"--pretty", "--pretty"}, {"--help=x"}, {"--notAField=1"}} {
		if out := run(t, path, 2, "", args...); out == "" {
			t.Errorf("missing diagnostic for %q", args)
		}
	}
}

func TestEmptyInputAndLimits(t *testing.T) {
	path := scriptFile(t, toolScript(command(driver(t)), "docs", "", Tool{Name: "list"}))
	if data := call(t, path, "").Arguments; string(data) != "{}" {
		t.Fatal(string(data))
	}
	if data := call(t, path, `{"a":1}`).Arguments; string(data) != `{"a":1}` {
		t.Fatal(string(data))
	}
	run(t, path, 2, "", "-")
	run(t, path, 2, " \n")
	for _, args := range [][]string{{"--fields"}, {"--fields", "a", "string"}, {"--fields", "x", "integer", "1.000000000000001"}, {"--fields", "a", "string", "\xff"}, {"{} {}"}} {
		if _, err := ParseInvoke(append([]string{"--server", "s", "--tool", "t"}, args...), nil); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	if _, err := ParseInvoke([]string{"--server", "s", "--tool", "t", "-"}, strings.NewReader(strings.Repeat(" ", maxInput)+"{}")); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatal(err)
	}
}

func TestUntrustedScriptMetadata(t *testing.T) {
	// All names must survive as data, including a case metacharacter and quote.
	marker := filepath.Join(t.TempDir(), "ran")
	attack := "'$(touch " + marker + ")`touch " + marker + "`*"
	key := "field" + attack
	schema, err := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{key: map[string]string{"type": "string", "description": attack}, "evil": map[string]string{"type": attack}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := Server{Name: "server" + attack, Tools: []Tool{{Name: "tool" + attack, Description: "\x00\r\n touch " + marker + "\n" + attack, InputSchema: schema}}}
	snapshot, err := catalog(command(driver(t)), []Server{srv}, nil)
	tree := snapshot.root
	if err != nil {
		t.Fatal(err)
	}
	path := scriptFile(t, tree.children["tools"].children[component(srv.Tools[0].Name)].script)
	run(t, path, 0, "", "--help")
	got := call(t, path, "", "--"+key, attack)
	var obj map[string]string
	if err := json.Unmarshal(got.Arguments, &obj); err != nil || obj[key] != attack || got.Tool != srv.Tools[0].Name || got.Server != srv.Name {
		t.Fatalf("metadata altered: %+v %v", got, err)
	}
	run(t, path, 2, "", "--evil=1")
	run(t, scriptFile(t, tree.children["search"].script), 0, "", "touch")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("metadata executed: %v", err)
	}
}

func TestSchemaFallback(t *testing.T) {
	tool := Tool{Name: "advanced", Description: strings.Repeat("x", scriptLimit), InputSchema: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"},"next":{"$ref":"#/definitions/next"}},"additionalProperties":{"type":"integer"}}`)}
	path := scriptFile(t, toolScript(command(driver(t)), "docs", "", tool))
	if got := run(t, path, 0, "", "--help"); len(got) > scriptLimit || !strings.Contains(got, "JSON object") {
		t.Errorf("bad short help (%d bytes)", len(got))
	}
	if got := call(t, path, "", "--code=007", "--limit=12"); string(got.Arguments) != `{"code":"007","limit":12}` {
		t.Fatal(string(got.Arguments))
	}
	run(t, path, 2, "", "--limit=abc")
	run(t, path, 2, "", "--next=abc")
	if got := call(t, path, "", `{"next":42}`); string(got.Arguments) != `{"next":42}` {
		t.Fatal(string(got.Arguments))
	}
}
