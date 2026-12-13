package dynaext

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Every workspace tool the model calls, directly or from a script, goes through the session's dispatcher in the turn the
// session runs, under the model's own call, and the model gets what the executor returned, image bytes included.
func TestWorkspaceToolsGoThroughTheDispatcher(t *testing.T) {
	script, _ := json.Marshal(map[string]string{"code": `return await tools.read({path: "notes.txt"});`})
	b := newSession(t,
		[]pigtest.Block{{Tool: "write", Input: `{"path":"notes.txt","content":"alpha\n"}`}},
		[]pigtest.Block{{Tool: "edit", Input: `{"path":"notes.txt","oldText":"alpha","newText":"beta"}`}},
		[]pigtest.Block{{Tool: "read", Input: `{"path":"shot.png"}`}},
		[]pigtest.Block{{Tool: "codemode", Input: string(script)}},
		[]pigtest.Block{{Tool: "bash", Input: `{"command":"cat notes.txt"}`}},
		[]pigtest.Block{{Text: "done"}})
	shot := pngBytes(t)
	if err := os.WriteFile(filepath.Join(b.dir, "shot.png"), shot, 0600); err != nil {
		t.Fatal(err)
	}
	b.turn(t, "work")
	calls := b.tools.recorded()
	var tools []string
	for _, c := range calls {
		tools = append(tools, c.req.Tool)
		if c.req.Turn != "turn_1" || c.req.Call == "" || c.result.Error != "" || c.result.IsError {
			t.Fatalf("call %+v", c)
		}
	}
	if !reflect.DeepEqual(tools, []string{"write", "edit", "read", "read", "bash"}) {
		t.Fatalf("calls %v", tools)
	}
	if nested := calls[3].req; nested.Root != "toolu_4_0" || nested.Call == nested.Root {
		t.Fatalf("the script's read: %+v", nested)
	}
	if bash := calls[4].req; bash.Root != bash.Call {
		t.Fatalf("bash: %+v", bash)
	}
	if data, _ := os.ReadFile(filepath.Join(b.dir, "notes.txt")); string(data) != "beta\n" {
		t.Fatalf("notes.txt %q", data)
	}
	if got := b.toolResult(t, 3); !strings.Contains(got, base64.StdEncoding.EncodeToString(shot)) {
		t.Fatalf("the image read: %.300s", got)
	}
	if got := b.toolResult(t, 4); !strings.Contains(got, "beta") {
		t.Fatalf("the script's result: %.300s", got)
	}
}

// PiG and an ACP agent's MCP server reading the same files from one executor get the same result.
func TestPiGAndMCPReadTheSame(t *testing.T) {
	b := newSession(t,
		[]pigtest.Block{{Tool: "read", Input: `{"path":"notes.txt","offset":2}`}},
		[]pigtest.Block{{Tool: "read", Input: `{"path":"shot.png"}`}},
		[]pigtest.Block{{Text: "done"}})
	if err := os.WriteFile(filepath.Join(b.dir, "notes.txt"), []byte("one\ntwo\nthree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.dir, "shot.png"), pngBytes(t), 0600); err != nil {
		t.Fatal(err)
	}
	b.turn(t, "read")
	server := sandboxmcp.New(b.tools.Dispatcher, func() contract.TurnID { return "turn_1" }, nil)
	for _, c := range b.tools.recorded() {
		got := callMCP(t, server, c.req.Tool, c.req.Args)
		var want []mcphttp.Content
		for _, block := range c.result.Content {
			want = append(want, mcphttp.Content{Type: block.Type, Text: block.Text, Data: block.Data, MimeType: block.MimeType})
		}
		if got.IsError || !reflect.DeepEqual(got.Content, want) {
			t.Fatalf("%s: MCP gave %+v, PiG %+v", c.req.Args, got.Content, want)
		}
	}
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func callMCP(t *testing.T, server http.Handler, tool string, args json.RawMessage) mcphttp.Result {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(body)))
	var resp mcphttp.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error != nil {
		t.Fatalf("MCP %s: %v %+v", rec.Body.String(), err, resp.Error)
	}
	var result mcphttp.Result
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// The calls of one message run in parallel, but an edit sees what a write before it in the message left, as with PiG's
// own file tools.
func TestFileChangesOfOneMessageRunInOrder(t *testing.T) {
	for range 20 {
		b := newSession(t,
			[]pigtest.Block{
				{Tool: "write", Input: `{"path":"a.txt","content":"one\n"}`},
				{Tool: "edit", Input: `{"path":"a.txt","oldText":"one","newText":"two"}`},
				{Tool: "edit", Input: `{"path":"a.txt","oldText":"two","newText":"three"}`},
			},
			[]pigtest.Block{{Text: "done"}})
		b.turn(t, "change it")
		if data, _ := os.ReadFile(filepath.Join(b.dir, "a.txt")); string(data) != "three\n" {
			t.Fatalf("a.txt %q after %+v", data, b.tools.recorded())
		}
	}
}

// A write that waits behind an earlier change of its message is never sent once its turn stops.
func TestAQueuedWriteIsDroppedWhenItsTurnStops(t *testing.T) {
	dispatched := make(chan contract.ToolRequest, 2)
	tools := dispatcherFunc(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		dispatched <- req
		return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ok"}}}
	})
	call := workspaceCall(tools, "write", func() contract.TurnID { return "turn_a" }, &callRoots{roots: map[string]string{}})
	order := &callOrder{}
	first, second := order.reserve(nil), order.reserve(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := call(extension.WithCallOrder(ctx, second), "toolu_2", json.RawMessage(`{"path":"a.txt","content":"x"}`), nil)
		done <- err
	}()
	cancel()
	first.Release()
	if err := <-done; err == nil || err.Error() != compute.NotRun {
		t.Fatalf("queued write after cancel: %v", err)
	}
	select {
	case req := <-dispatched:
		t.Fatalf("dispatched %+v", req)
	default:
	}
}

type dispatcherFunc func(context.Context, contract.ToolRequest) contract.ToolResult

func (f dispatcherFunc) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	return f(ctx, req)
}

// An agent's bare session declares the workspace tools its grant names, runs them through its dispatcher, and has no dyna
// tools, codemode or post.
func TestAnAgentsWorkspaceExtensionDeclaresItsGrant(t *testing.T) {
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "grep", Input: `{"pattern":"needle"}`}},
		[]pigtest.Block{{Tool: "read", Input: `{"path":"notes.txt"}`}},
		[]pigtest.Block{{Text: "found"}})
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("a needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := shell.New(shell.Config{After: time.After})
	t.Cleanup(jobs.Close)
	tools := &recorder{Dispatcher: compute.New(jobs).Bind(contract.ToolScope{Dir: dir, Worker: true, Tools: contract.AgentReadOnlyTools})}
	agentDir := pigtest.AgentDir(t, model, `{}`)
	harness, err := pig.Open(context.Background(), pig.Config{
		Dir: dir, AgentDir: agentDir, SessionDir: filepath.Join(agentDir, "sessions"), Bare: true, Tools: contract.AgentReadOnlyTools,
		Model:      contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		Extensions: []extension.InlineExtension{Workspace(Config{Tools: tools, Turn: func() contract.TurnID { return "agent_1" }, Worker: true, ToolNames: contract.AgentReadOnlyTools})},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = harness.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := harness.Start(ctx, "agent_1", []contract.TurnInput{{Delivery: 1, Text: "find the needle"}}, func() {}); err != nil {
		t.Fatal(err)
	}
	var called []string
	for _, c := range tools.recorded() {
		called = append(called, c.req.Tool)
		if c.req.Turn != "agent_1" || c.result.Error != "" || c.result.IsError {
			t.Fatalf("call %+v", c)
		}
	}
	if !reflect.DeepEqual(called, []string{"grep", "read"}) {
		t.Fatalf("calls %v", called)
	}
	var declared []string
	for _, raw := range model.Requests()[0].Tools {
		var tool struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatal(err)
		}
		declared = append(declared, tool.Name)
	}
	slices.Sort(declared)
	if want := slices.Sorted(slices.Values(contract.AgentReadOnlyTools)); !slices.Equal(declared, want) {
		t.Fatalf("declared %v, want %v", declared, want)
	}
}
