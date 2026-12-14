package dynaext

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// session is a session with the extension, whose dyna server records each post the engine would receive.
type session struct {
	harness    *pig.Harness
	model      *pigtest.Model
	dir        string
	mu         sync.Mutex
	posts      []json.RawMessage
	interrupts *Interrupts
	shell      *shell.Server
	tools      *recorder
	turns      atomic.Int32 // the turns run, each with an ID of its own
}

// recorder records each workspace call the session makes and the executor's result.
type recorder struct {
	compute.Dispatcher
	mu    sync.Mutex
	calls []recorded
}

type recorded struct {
	req    contract.ToolRequest
	result contract.ToolResult
}

func (r *recorder) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	result := r.Dispatcher.Call(ctx, req)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recorded{req, result})
	return result
}

func (r *recorder) recorded() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// turnID is the ID of the turn running now, as the box's runner gives it.
func (b *session) turnID() contract.TurnID {
	return contract.TurnID(fmt.Sprintf("turn_%d", b.turns.Load()))
}

func newSession(t *testing.T, script ...[]pigtest.Block) *session {
	t.Helper()
	return newSessionOn(t, "test-model", nil, script...)
}

// newSessionOn is newSession on the named model of pigtest.AgentDir.
func newSessionOn(t *testing.T, model string, extra []extension.InlineExtension, script ...[]pigtest.Block) *session {
	return newSessionShell(t, model, extra, shell.Config{After: time.After}, script...)
}

func newSessionShell(t *testing.T, model string, extra []extension.InlineExtension, config shell.Config, script ...[]pigtest.Block) *session {
	t.Helper()
	b := &session{model: pigtest.NewModel(script...), dir: t.TempDir(), interrupts: NewInterrupts()}
	dyna, err := dynamcp.New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		if method != contract.MethodPost {
			return nil, &contract.Error{Code: contract.ErrInvalid, Message: "unexpected " + string(method)}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.posts = append(b.posts, body)
		return []byte(`{"event":"ev_1"}`), nil
	}, nil, post.Preparer{Dir: b.dir, Upload: func(context.Context, string) (contract.Attachment, error) { return contract.Attachment{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	b.open(t, dyna, model, extra, config)
	return b
}

// open starts the session's harness with dyna as its Dyna server.
func (b *session) open(t *testing.T, dyna *dynamcp.Server, model string, extra []extension.InlineExtension, config shell.Config) {
	t.Helper()
	server := shell.New(config)
	b.shell = server
	b.tools = &recorder{Dispatcher: compute.New(server).Bind(contract.ToolScope{Dir: b.dir})}
	t.Cleanup(func() { server.Close() })
	// The dyna server is listed as a box lists it: deferred, with post direct.
	mcp := httptest.NewServer(dyna)
	t.Cleanup(mcp.Close)
	// github and docs stand for the box's other servers: here they serve the same tools under their own names.
	server1 := `"url":"` + mcp.URL + `","exposure":"deferred","toolExposure":{"post":"direct"}`
	agentDir := pigtest.AgentDir(t, b.model, `{"dyna":{`+server1+`},"github":{`+server1+`},"docs":{`+server1+`}}`)
	var err error
	b.harness, err = pig.Open(context.Background(), pig.Config{
		Dir:        b.dir,
		AgentDir:   agentDir,
		SessionDir: filepath.Join(agentDir, "sessions"),
		Model:      contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: model, Thinking: contract.ThinkingLow},
		Extensions: append([]extension.InlineExtension{Extension(Config{Tools: b.tools, Turn: b.turnID, Dyna: dyna, Interrupts: b.interrupts})}, extra...),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.harness.Close() })
}

// turn runs a turn with the texts as its inputs, in order.
func (b *session) turn(t *testing.T, texts ...string) contract.TurnEnded {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inputs := make([]contract.TurnInput, len(texts))
	for i, text := range texts {
		inputs[i] = contract.TurnInput{Delivery: contract.DeliverySeq(i + 1), Text: text}
	}
	b.turns.Add(1)
	result, err := b.harness.Start(ctx, b.turnID(), inputs, func() {})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// sent is the nth post the engine received.
func (b *session) sent(t *testing.T, n int) contract.PostRequest {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if n >= len(b.posts) {
		t.Fatalf("%d posts, not %d", len(b.posts), n+1)
	}
	var request contract.PostRequest
	if err := json.Unmarshal(b.posts[n], &request); err != nil {
		t.Fatal(err)
	}
	return request
}

// toolResult is the text of the tool result in the nth request's last message.
func (b *session) toolResult(t *testing.T, n int) string {
	t.Helper()
	messages := b.model.Requests()[n].Messages
	return string(messages[len(messages)-1])
}

func TestAPostWithEndTurnEndsTheTurn(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Text: "Done."}, {Tool: "mcp__dyna__post", Input: `{"action":"send","text":"the reply","endTurn":true}`}})
	result := b.turn(t, "reply with a post")
	if result.Final != "" || !reflect.DeepEqual(result.EndPosts, []contract.EventID{"ev_1"}) {
		t.Fatalf("result %+v", result)
	}
	if sent := b.sent(t, 0); sent.Text != "the reply" || sent.ToolCallID != "toolu_1_1" {
		t.Fatalf("post %+v", sent)
	}
}

// A script's call never ends the turn, so its post says the turn goes on, and carries the script's own call ID.
func TestAPostFromAScriptDoesNotEndTheTurn(t *testing.T) {
	script, _ := json.Marshal(map[string]string{"code": `const r = await tools.mcp__dyna__post({action: "send", text: "progress", endTurn: true}); return JSON.stringify(r.structuredContent);`})
	b := newSession(t, []pigtest.Block{{Tool: "codemode", Input: string(script)}}, []pigtest.Block{{Text: "finished"}})
	result := b.turn(t, "post from a script")
	if result.Final != "finished" || result.EndPosts != nil {
		t.Fatalf("result %+v", result)
	}
	if sent := b.sent(t, 0); sent.ToolCallID != "toolu_1_0" {
		t.Fatalf("post %+v", sent)
	}
	if got := b.toolResult(t, 1); !strings.Contains(got, `turnContinues`) {
		t.Fatalf("tool result %s", got)
	}
}

// A Dyna server outside the box hears each call under the harness's own ID, and a script's nested call under the script's:
// a direct call through the extension, a deferred one through MCP, and a script's.
func TestARemoteDynaCallCarriesItsOwnIDAndItsRoot(t *testing.T) {
	script, _ := json.Marshal(map[string]string{"code": `await tools.mcp__dyna__post({action: "send", text: "progress"}); return "ok";`})
	b := &session{model: pigtest.NewModel(
		[]pigtest.Block{{Tool: "tool_search", Input: `{"query":"mcp__dyna__goal"}`}},
		[]pigtest.Block{{Tool: "mcp__dyna__goal", Input: `{"action":"list"}`}},
		[]pigtest.Block{{Tool: "codemode", Input: string(script)}},
		[]pigtest.Block{{Tool: "mcp__dyna__post", Input: `{"text":"the reply"}`}},
		[]pigtest.Block{{Text: "done"}},
	), dir: t.TempDir(), interrupts: NewInterrupts()}
	var mu sync.Mutex
	var got [][3]string
	dyna, err := dynamcp.NewRemote(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		mu.Lock()
		defer mu.Unlock()
		name := strings.TrimPrefix(req.Tool, "mcp__dyna__")
		if strings.Contains(string(req.Args), contract.ToolCallIDArgument) {
			t.Errorf("%s went on with its root in the arguments", name)
		}
		got = append(got, [3]string{name, req.Call, req.Root})
		return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: `{"event":"ev_1"}`}}, Structured: json.RawMessage(`{"event":"ev_1"}`)}
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	b.open(t, dyna, "test-model", nil, shell.Config{After: time.After})
	if result := b.turn(t, "use dyna"); result.Final != "done" {
		t.Fatalf("result %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][3]string{{"goal", "toolu_2_0", "toolu_2_0"}, {"post", got[1][1], "toolu_3_0"}, {"post", "toolu_4_0", "toolu_4_0"}}
	if !reflect.DeepEqual(got, want) || got[1][1] == "toolu_3_0" || got[1][1] == "" {
		t.Fatalf("got %v", got)
	}
}

func TestBashRunsInTheSessionTree(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"pwd; exit 3"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "where am I")
	if got := b.toolResult(t, 1); !strings.Contains(got, b.dir) || !strings.Contains(got, ": exit 3]") || strings.Contains(got, `"is_error":true`) {
		t.Fatalf("tool result %s", got)
	}
}

// The model reads the end of a long output, and the whole output is in the file the note names.
func TestALongOutputIsCutToItsEnd(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"seq -w 000000001 000020000"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "count")
	got := b.toolResult(t, 1)
	if len(got) > 14<<10 || strings.Contains(got, `000000001\n`) || !strings.Contains(got, `\n000020000\n`) {
		t.Fatalf("not cut to its end: %.200s", got)
	}
	_, after, ok := strings.Cut(got, "Full output: ")
	path, _, _ := strings.Cut(after, " ")
	whole, err := os.ReadFile(path)
	if !ok || err != nil || !strings.HasPrefix(string(whole), "000000001\n000000002\n") {
		t.Fatalf("full output at %q: %v", path, err)
	}
}

func TestReadCapsLeaveContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, text, notice string
	}{
		{"lines", strings.Repeat("short\n", 1100), "Showing lines 1-1000 of 1100. Use offset=1001"},
		{"bytes", strings.Repeat(strings.Repeat("x", 1023)+"\n", 30), "Showing lines 1-25 of 30 (25.0KB limit). Use offset=26"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSession(t, []pigtest.Block{{Tool: "read", Input: `{"path":"large.txt"}`}}, []pigtest.Block{{Text: "ok"}})
			if err := os.WriteFile(filepath.Join(b.dir, "large.txt"), []byte(strings.TrimSuffix(tc.text, "\n")), 0600); err != nil {
				t.Fatal(err)
			}
			b.turn(t, "read it")
			if got := b.toolResult(t, 1); !strings.Contains(got, tc.notice) {
				t.Fatalf("missing %q at end of result: %s", tc.notice, got[max(0, len(got)-160):])
			}
			for _, tool := range b.model.Requests()[0].Tools {
				if strings.Contains(string(tool), `"name":"read"`) && !strings.Contains(string(tool), "1000 lines or 25.0KB") {
					t.Fatalf("incorrect read description: %s", tool)
				}
			}
		})
	}
}

func TestCodemodeOutputCapCanBeOverridden(t *testing.T) {
	const source = `return "x".repeat(16000);`
	for _, tc := range []struct {
		name, code string
		truncated  bool
	}{
		{"default", source, true},
		{"explicit", `// @options: {"max_output_tokens": 5000}` + "\n" + source, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, _ := json.Marshal(map[string]string{"code": tc.code})
			b := newSession(t, []pigtest.Block{{Tool: "codemode", Input: string(args)}}, []pigtest.Block{{Text: "ok"}})
			b.turn(t, "run script")
			got := b.toolResult(t, 1)
			if strings.Contains(got, "Warning: truncated output") != tc.truncated {
				t.Fatalf("unexpected truncation: %.180s", got)
			}
			if tc.truncated && !strings.Contains(got, "Full output:") {
				t.Fatal("missing path to full output")
			}
		})
	}
}

func TestJobListsTheBackgroundJobs(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"echo listed"}`}}, []pigtest.Block{{Tool: "job", Input: `{"action":"list"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "list")
	if got := b.toolResult(t, 2); !strings.Contains(got, `\texit 0\techo listed`) {
		t.Fatalf("tool result %s", got)
	}
}

// The first request's head names the dyna tools a search or script reaches; tool_search's description points at it,
// and no servers section is sent.
func TestTheHeadNamesTheDynaToolsASearchReaches(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "hi")
	request := b.model.Requests()[0]
	system := string(request.System)
	if !strings.Contains(system, `<deferred_tools>\nTools not declared to you yet`) || !strings.Contains(system, `\nmcp__dyna__:`) || !strings.Contains(system, `\n- session: `) || strings.Contains(system, "<mcp_servers>") {
		t.Fatalf("system prompt: %s", system)
	}
	var search bool
	for _, tool := range request.Tools {
		search = search || strings.Contains(string(tool), "The `deferred_tools` section of the system prompt names the tools")
	}
	if !search {
		t.Fatal("tool_search's description does not name the section")
	}
}

// filler makes a turn big enough for a compaction to have something to summarize before the kept recent turn.
var filler = strings.Repeat("word ", 20000)

// toolNames is the names of the tools a request declares at its top level.
func toolNames(t *testing.T, request pigtest.Request) []string {
	t.Helper()
	names := make([]string, len(request.Tools))
	for i, tool := range request.Tools {
		var named struct{ Name string }
		if err := json.Unmarshal(tool, &named); err != nil {
			t.Fatal(err)
		}
		names[i] = named.Name
	}
	return names
}

// compact compacts the conversation, as an idle box does.
func (b *session) compact(t *testing.T) {
	t.Helper()
	if got, err := b.harness.Compact(context.Background(), 0); err != nil || !got.Compacted {
		t.Fatalf("compaction %+v, %v", got, err)
	}
}

// last is the names of the tools the latest request declared.
func (b *session) last(t *testing.T) []string {
	t.Helper()
	requests := b.model.Requests()
	return toolNames(t, requests[len(requests)-1])
}

// loadGoalAndRoom loads the goal and room tools with one search each, then calls goal in the way the test says.
func loadGoalAndRoom(call pigtest.Block) [][]pigtest.Block {
	return [][]pigtest.Block{
		{{Tool: "tool_search", Input: `{"query":"mcp__dyna__goal","limit":1}`}},
		{{Tool: "tool_search", Input: `{"query":"mcp__dyna__room","limit":1}`}},
		{call},
		{{Text: "ok"}},
		{{Text: "ok2"}},
		{{Text: "the summary"}},
		{{Text: "after"}},
	}
}

func goalCall() pigtest.Block {
	return pigtest.Block{Tool: "mcp__dyna__goal", Input: `{"action":"list"}`}
}

// A compaction keeps a loaded tool that was called, and unloads one that was not; the base tools stay.
func TestACompactionUnloadsALoadedToolNothingCalled(t *testing.T) {
	b := newSession(t, loadGoalAndRoom(goalCall())...)
	b.turn(t, "hi "+filler)
	b.turn(t, "more "+filler)
	b.compact(t)
	b.turn(t, "again")
	got := b.last(t)
	for _, want := range []string{"read", "bash", "edit", "write", "codemode", "job", "mcp__dyna__post", "tool_search", "mcp__dyna__goal"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s is not declared after the compaction: %v", want, got)
		}
	}
	if slices.Contains(got, "mcp__dyna__room") {
		t.Errorf("room, loaded and never called, is still declared: %v", got)
	}
}

// A call from a script counts as a use.
func TestAToolCalledFromAScriptSurvivesACompaction(t *testing.T) {
	script, _ := json.Marshal(map[string]string{"code": `await tools.mcp__dyna__goal({action: "list"}); return "done";`})
	b := newSession(t, loadGoalAndRoom(pigtest.Block{Tool: "codemode", Input: string(script)})...)
	b.turn(t, "hi "+filler)
	b.turn(t, "more "+filler)
	b.compact(t)
	b.turn(t, "again")
	if got := b.last(t); !slices.Contains(got, "mcp__dyna__goal") || slices.Contains(got, "mcp__dyna__room") {
		t.Fatalf("declared %v", got)
	}
}

// Nothing is unloaded until a compaction.
func TestNoToolIsUnloadedWithoutACompaction(t *testing.T) {
	b := newSession(t, loadGoalAndRoom(goalCall())...)
	b.turn(t, "hi "+filler)
	b.turn(t, "more "+filler)
	if got := b.last(t); !slices.Contains(got, "mcp__dyna__room") || !slices.Contains(got, "mcp__dyna__goal") {
		t.Fatalf("declared %v", got)
	}
}

// What counts as used is what was called since the previous compaction: a tool used before the first one is unloaded at
// the second when the window between them did not call it.
func TestTheUsedToolsResetAfterEachCompaction(t *testing.T) {
	script := loadGoalAndRoom(goalCall())
	script = append(script[:6], []pigtest.Block{{Text: "ok3"}}, []pigtest.Block{{Text: "ok4"}}, []pigtest.Block{{Text: "the second summary"}}, []pigtest.Block{{Text: "after"}})
	b := newSession(t, script...)
	b.turn(t, "hi "+filler)
	b.turn(t, "more "+filler)
	b.compact(t)
	b.turn(t, "quiet")
	b.turn(t, "again "+filler)
	if got := b.last(t); !slices.Contains(got, "mcp__dyna__goal") {
		t.Fatalf("goal, used before the first compaction, is unloaded before the second: %v", got)
	}
	b.compact(t)
	b.turn(t, "last")
	if got := b.last(t); slices.Contains(got, "mcp__dyna__goal") {
		t.Fatalf("goal, not called since the first compaction, is still declared: %v", got)
	}
}

// A search without a limit loads three tools.
func TestASearchLoadsThreeToolsUnlessTheModelSaysMore(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "tool_search", Input: `{"query":"mcp__dyna"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "hi")
	if got := b.toolResult(t, 1); !strings.Contains(got, "Loaded 3 tools") {
		t.Fatalf("tool result %s", got)
	}
	var schema string
	for _, tool := range b.model.Requests()[0].Tools {
		if strings.Contains(string(tool), `"name":"tool_search"`) {
			schema = string(tool)
		}
	}
	if !strings.Contains(schema, "Defaults to 3.") || strings.Contains(schema, "Defaults to 8") {
		t.Fatalf("tool_search schema: %s", schema)
	}
}

// On a route that takes tool changes mid-conversation, the head after a compaction declares what the session has, so
// the unloaded tool's definition is gone from the request and no removal note stands in its place (dyna patch P11).
func TestTheHeadAfterACompactionDeclaresOnlyTheToolsLeft(t *testing.T) {
	b := newSessionOn(t, "tools-model", nil, loadGoalAndRoom(goalCall())...)
	b.turn(t, "hi "+filler)
	b.turn(t, "more "+filler)
	b.compact(t)
	b.turn(t, "again")
	requests := b.model.Requests()
	last := requests[len(requests)-1]
	if strings.Contains(string(last.System), "mcp__dyna__room") && !strings.Contains(string(last.System), "deferred_tools") {
		t.Fatal("room is named outside the deferred tools")
	}
	if slices.Contains(toolNames(t, last), "mcp__dyna__room") {
		t.Fatalf("room is declared at the top level: %v", toolNames(t, last))
	}
	for _, message := range last.Messages {
		if strings.Contains(string(message), "tool_removal") || strings.Contains(string(message), "mcp__dyna__room") {
			t.Fatalf("the request still carries room: %.300s", message)
		}
	}
}

// A result of the github server and of any other server but dyna sits in the outside wrapper, with no author; dyna's
// own tools and PiG's are left as they are.
func TestMCPResultsAreOutsideTextExceptDynas(t *testing.T) {
	post := `{"action":"send","text":"x"}`
	b := newSession(t,
		[]pigtest.Block{{Tool: "mcp__github__post", Input: post}, {Tool: "mcp__docs__post", Input: post}, {Tool: "mcp__dyna__post", Input: post}, {Tool: "bash", Input: `{"command":"echo hi"}`}},
		[]pigtest.Block{{Text: "ok"}})
	b.turn(t, "call them")
	got := b.toolResult(t, 1)
	for _, want := range []string{`<outside source=\"github\">\n`, `<outside source=\"mcp docs\">\n`} {
		if strings.Count(got, want) != 1 {
			t.Fatalf("want one %s in %s", want, got)
		}
	}
	if strings.Count(got, "<outside") != 2 || strings.Contains(got, "author") {
		t.Fatalf("tool results %s", got)
	}
}

// Only text blocks change; an image, the structured content and the error flag are left to PiG as they were.
func TestOutsideResultLeavesImagesStructuredContentAndErrorsAlone(t *testing.T) {
	image := map[string]any{"type": "image", "data": "AAAA", "mimeType": "image/png"}
	event := extension.CustomToolResultEvent{ToolName: "mcp__docs__shot", ToolResultEventBase: extension.ToolResultEventBase{
		Content: []any{map[string]any{"type": "text", "text": "a"}, image}, StructuredContent: json.RawMessage(`{"k":1}`), IsError: true}}
	got, err := outsideResult(context.Background(), event)
	if err != nil || got.IsError != nil || string(got.StructuredContent) != `{"k":1}` || len(got.Content) != 2 || !reflect.DeepEqual(got.Content[1], image) {
		t.Fatalf("%+v %v", got, err)
	}
	if want := (map[string]any{"type": "text", "text": "<outside source=\"mcp docs\">\na\n</outside>"}); !reflect.DeepEqual(got.Content[0], want) {
		t.Fatalf("%+v", got.Content[0])
	}
	// A tool of a server whose name merely starts with dyna or github is read by its own name.
	for tool, source := range map[string]string{"mcp__github-x__t": "mcp github-x", "mcp__dynamo__t": "mcp dynamo"} {
		event.ToolName = tool
		if got, _ := outsideResult(context.Background(), event); !strings.Contains(got.Content[0].(map[string]any)["text"].(string), `source="`+source+`"`) {
			t.Fatalf("%s: %+v", tool, got.Content[0])
		}
	}
}

// The limit: a script that calls a github tool reads the raw result, and the script's own output reaches the model unwrapped.
func TestAScriptsMCPCallGetsTheRawResult(t *testing.T) {
	script, _ := json.Marshal(map[string]string{"code": `const r = await tools.mcp__github__post({action: "send", text: "x"}); return r.content[0].text;`})
	b := newSession(t, []pigtest.Block{{Tool: "codemode", Input: string(script)}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "script")
	if got := b.toolResult(t, 1); strings.Contains(got, "<outside") || !strings.Contains(got, `ev_1`) {
		t.Fatalf("tool result %s", got)
	}
}

// An extension's tool with codemode exposure, which tool_search loads too, is unloaded at a compaction like a deferred one.
func TestACodemodeExposureToolIsUnloadedAtACompaction(t *testing.T) {
	helper := extension.NamedInlineExtension{Name: "helper", Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name:        "helper",
			Label:       "helper",
			Description: "Only reachable from scripts, or loaded by a search.",
			Parameters:  json.RawMessage(`{"type":"object"}`),
			Exposure:    extension.ToolExposureCodemode,
			Execute: func(context.Context, string, json.RawMessage, extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return extension.AgentToolResult{}, nil
			},
		})
		return nil
	}}
	script := loadGoalAndRoom(goalCall())
	script[1] = []pigtest.Block{{Tool: "tool_search", Input: `{"query":"helper","limit":1}`}}
	b := newSessionOn(t, "test-model", []extension.InlineExtension{helper}, script...)
	b.turn(t, "hi "+filler)
	if got := b.last(t); !slices.Contains(got, "helper") {
		t.Fatalf("a search did not load helper: %v", got)
	}
	b.turn(t, "more "+filler)
	b.compact(t)
	b.turn(t, "again")
	if got := b.last(t); slices.Contains(got, "helper") || !slices.Contains(got, "mcp__dyna__goal") {
		t.Fatalf("declared %v", got)
	}
}
