package pig

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// config is a session on the model, with the given MCP servers.
func config(t *testing.T, model *pigtest.Model, mcpServers string) Config {
	dir := pigtest.AgentDir(t, model, mcpServers)
	return Config{
		Dir:          t.TempDir(),
		AgentDir:     dir,
		SessionDir:   filepath.Join(dir, "sessions"),
		Model:        contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		Instructions: "You are ses_test.",
	}
}

func open(t *testing.T, model *pigtest.Model, extensions ...extension.InlineExtension) *Harness {
	t.Helper()
	c := config(t, model, "")
	c.Extensions = extensions
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func start(t *testing.T, h *Harness, texts ...string) contract.TurnEnded {
	t.Helper()
	inputs := make([]contract.TurnInput, len(texts))
	for i, text := range texts {
		inputs[i] = contract.TurnInput{Delivery: contract.DeliverySeq(i + 1), Text: text}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	started := false
	result, err := h.Start(ctx, "turn_a", inputs, func() { started = true })
	if err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("the turn never reported that it started")
	}
	return result
}

// testTool is a tool an extension registers, with a fixed result.
func testTool(name string, result extension.AgentToolResult) extension.InlineExtension {
	return extension.NamedInlineExtension{Name: "test-" + name, Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name: name, Label: name, Description: "A test tool.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			Execute: func(context.Context, string, json.RawMessage, extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return result, nil
			},
		})
		return nil
	}}
}

func TestATurnAnswersAndRecordsTheSession(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "hello"}})
	h := open(t, model)
	result := start(t, h, "say hello")
	if result.Outcome != contract.TurnCompleted || result.Final != "hello" || result.Usage.Model != "test-model" || result.Usage.InputTokens != 10 || result.Usage.OutputTokens != 5 {
		t.Fatalf("result %+v", result)
	}
	if _, err := os.Stat(h.SessionFile()); err != nil {
		t.Fatalf("session file: %v", err)
	}
}

// The appended instructions reach the model, and nothing points it at documentation that is not in the box.
func TestTheSystemPromptCarriesTheInstructionsAndNoDocs(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "ok"}})
	start(t, open(t, model), "hi")
	system := string(model.Requests()[0].System)
	if !strings.Contains(system, "You are ses_test.") {
		t.Fatalf("instructions missing from %s", system)
	}
	for _, docs := range []string{"docs/extensions.md", "documentation"} {
		if strings.Contains(system, docs) {
			t.Fatalf("the prompt names documentation (%q): %s", docs, system)
		}
	}
}

// Inputs that arrive together are each a user message of the first request.
func TestEachInputOfABatchIsItsOwnMessageInTheFirstRequest(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "both"}})
	result := start(t, open(t, model), "first", "second")
	messages := model.Requests()[0].Messages
	if len(messages) != 2 || !strings.Contains(string(messages[0]), "first") || !strings.Contains(string(messages[1]), "second") {
		t.Fatalf("messages %s", messages)
	}
	if result.Final != "both" {
		t.Fatalf("result %+v", result)
	}
}

// A tool whose result terminates the batch ends the turn with its post as the reply, and no further request is made.
func TestAPostThatEndsTheTurn(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "Posting."}, {Tool: "post_test", Input: `{}`}})
	h := open(t, model, testTool("post_test", extension.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "posted"}}, Details: EndPost{EndPost: "ev_1"}, Terminate: true}))
	result := start(t, h, "post it")
	if result.Final != "" || !reflect.DeepEqual(result.EndPosts, []contract.EventID{"ev_1"}) {
		t.Fatalf("result %+v", result)
	}
	if n := len(model.Requests()); n != 1 {
		t.Fatalf("%d requests after the turn ended", n)
	}
}

// A large batch must not stall on its unread event channel.
func TestALargeBatchDoesNotStallTheSession(t *testing.T) {
	var calls atomic.Int32
	counter := extension.NamedInlineExtension{Name: "test-count", Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name: "count", Label: "count", Description: "Counts.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			Execute: func(context.Context, string, json.RawMessage, extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				calls.Add(1)
				return extension.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "1"}}}, nil
			},
		})
		return nil
	}}
	callsBatch := make([]pigtest.Block, 200)
	for i := range callsBatch {
		callsBatch[i] = pigtest.Block{Tool: "count", Input: `{}`}
	}
	model := pigtest.NewModel(callsBatch, []pigtest.Block{{Text: "finished"}})
	result := start(t, open(t, model, counter), "count")
	if result.Final != "finished" || calls.Load() != 200 {
		t.Fatalf("result %+v after %d calls", result, calls.Load())
	}
}

func TestOldServerConfigCannotActivateTools(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "ready"}})
	c := config(t, model, `{"gone":{"url":"http://127.0.0.1:1/mcp","exposure":"direct"}}`)
	c.Bare, c.SkipBuiltinTools = true, true
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "hello")
	if tools := h.session.GetAllTools(); len(tools) != 0 {
		t.Fatalf("unexpected tools: %+v", tools)
	}
}

// A new box continues the conversation its session folder holds.
func TestOpenContinuesTheNewestSession(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}})
	c := config(t, model, "")
	first, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	start(t, first, "remember one")
	path := first.SessionFile()
	_ = first.Close()
	second, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.SessionFile() != path {
		t.Fatalf("opened %s, not %s", second.SessionFile(), path)
	}
	start(t, second, "and two")
	if messages := model.Requests()[1].Messages; len(messages) != 3 {
		t.Fatalf("the second turn sent %d messages: %s", len(messages), messages)
	}
}

// PiG compares models by provider and ID. A window-only edit still has to reach
// the running agent, including when a profile goes back to the default.
func TestProfileContextWindow(t *testing.T) {
	for _, tc := range []struct {
		id          string
		window      int
		clearedPath string
	}{
		{"test-model", 200_000, "boundary"},         // restoring the smaller models.json window no longer fits
		{"claude-opus-4-8", 1_000_000, "unchanged"}, // PiG catalog
	} {
		t.Run(tc.id, func(t *testing.T) {
			model := pigtest.NewModel()
			model.InputTokens = 300_000
			c := config(t, model, "")
			c.Model.ID, c.Model.ContextWindow = tc.id, 600_000
			h, err := Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if got := h.session.Model().Capabilities.ContextWindow; got != 600_000 {
				t.Fatalf("opening window = %d", got)
			}
			start(t, h, "hello")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			c.Model.ContextWindow = 0
			if moved, err := h.TransferModel(ctx, "cancelled", c.Model, 0, ""); err != nil || moved.Path != harness.TransferAborted || h.session.Model().Capabilities.ContextWindow != 600_000 {
				t.Fatalf("aborted edit: %+v %v, window %d", moved, err, h.session.Model().Capabilities.ContextWindow)
			}
			for _, edit := range []struct {
				window, want int
				path         string
			}{{800_000, 800_000, "unchanged"}, {0, tc.window, tc.clearedPath}} {
				c.Model.ContextWindow = edit.window
				moved, err := h.TransferModel(t.Context(), "turn_b", c.Model, 0, "")
				if err != nil || moved.Path != edit.path || moved.TokensBefore < int64(model.InputTokens) {
					t.Fatalf("same-model transfer: %+v %v", moved, err)
				}
				if got := h.session.Model().Capabilities.ContextWindow; got != edit.want {
					t.Fatalf("active window = %d, want %d", got, edit.want)
				}
			}
		})
	}
}

// The selected window must survive PiG resolving the model again for a request.
// The registry's 272k window would leave only the Responses minimum after this turn.
func TestProfileContextWindowOnResponsesRequests(t *testing.T) {
	var budget atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			MaxOutputTokens int64 `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		budget.Store(request.MaxOutputTokens)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}

data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","content_index":0,"delta":"done"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}}

data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":268995,"output_tokens":5,"total_tokens":269000}}}

`)
	}))
	defer server.Close()
	dir := t.TempDir()
	models := `{"providers":{"openai":{"baseUrl":"` + server.URL + `/v1","apiKey":"box","models":[{"id":"custom/test","api":"openai-responses","reasoning":true,"input":["text"],"contextWindow":272000,"maxTokens":128000}]}}}`
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	model := contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "custom/test", ContextWindow: 1_000_000, Thinking: contract.ThinkingMax}
	h, err := Open(t.Context(), Config{Dir: t.TempDir(), AgentDir: dir, SessionDir: filepath.Join(dir, "sessions"), Model: model, Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if result := start(t, h, "hello"); result.Final != "done" || result.Usage.InputTokens != 268_995 {
		t.Fatalf("first turn: %+v", result)
	}
	if result := start(t, h, "continue"); result.Final != "done" || budget.Load() != 128_000 {
		t.Fatalf("continuation: max_output_tokens = %d, want 128000, result %+v", budget.Load(), result)
	}
	model.ContextWindow = 320_000
	if moved, err := h.TransferModel(t.Context(), "edit", model, 0, ""); err != nil || moved.Path != "unchanged" {
		t.Fatalf("window change: %+v %v", moved, err)
	}
	if result := start(t, h, "continue"); result.Final != "done" || budget.Load() <= 16 || budget.Load() > 320_000-269_000 {
		t.Fatalf("after window change: max_output_tokens = %d, result %+v", budget.Load(), result)
	}
}

func TestTransferToTheSameModelIsUnchanged(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "hello"}})
	h := open(t, model)
	start(t, h, "hi")
	var kinds []contract.ActivityKind
	h.Activity = func(_ contract.TurnID, kind contract.ActivityKind, _ string) { kinds = append(kinds, kind) }
	result, err := h.TransferModel(context.Background(), "turn_b", contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingHigh}, 50_000, "")
	if err != nil || result.Path != "unchanged" || result.TokensBefore == 0 || !reflect.DeepEqual(kinds, []contract.ActivityKind{contract.ActivityModelWait}) {
		t.Fatalf("%+v %v %v", result, err, kinds)
	}
	if level := h.session.ThinkingLevel(); level != "high" {
		t.Fatalf("thinking %s", level)
	}
}

// A provider the box does not have is refused, so the turn fails without a model change.
func TestTransferToAnUnknownModelIsRefused(t *testing.T) {
	h := open(t, pigtest.NewModel())
	_, err := h.TransferModel(context.Background(), "turn_b", contract.ModelChoice{Provider: "no-such-provider", ID: "m", Thinking: contract.ThinkingLow}, 0, "")
	if !errors.Is(err, harness.ErrRefused) || h.session.Model().ID != "test-model" {
		t.Fatalf("err %v on %s", err, h.session.Model().ID)
	}
}

// longTurns are three turns that leave 16,000 tokens of context, more than small-model can take, the first two of about
// 7,500 tokens each, which a summary can replace. The model answers each with "read".
func longTurns(t *testing.T, model *pigtest.Model, h *Harness) {
	t.Helper()
	start(t, h, strings.Repeat("word ", 6_000))
	start(t, h, strings.Repeat("more ", 6_000))
	model.InputTokens = 16_000
	start(t, h, "read this")
	model.InputTokens = 0
}

// A conversation too big for the new model is summarized first, and the session moves.
func TestTransferToASmallerModelCompacts(t *testing.T) {
	read := []pigtest.Block{{Text: "read"}}
	model := pigtest.NewModel(read, read, read, []pigtest.Block{{Text: "the summary"}})
	h := open(t, model)
	longTurns(t, model, h)
	var kinds []contract.ActivityKind
	h.Activity = func(_ contract.TurnID, kind contract.ActivityKind, _ string) { kinds = append(kinds, kind) }
	result, err := h.TransferModel(context.Background(), "turn_b", contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "small-model", Thinking: contract.ThinkingLow}, 0, "")
	if !reflect.DeepEqual(kinds, []contract.ActivityKind{contract.ActivityModel, contract.ActivityCompaction}) {
		t.Fatalf("transfer activity: %v", kinds)
	}
	if err != nil || result.Path != "compacted" || result.TokensAfter >= result.TokensBefore || h.session.Model().ID != "small-model" {
		t.Fatalf("%+v %v on %s", result, err, h.session.Model().ID)
	}
}

// The compaction trigger is the session's from the transfer on: a conversation over it is summarized.
func TestTransferAppliesTheCompactionTrigger(t *testing.T) {
	read := []pigtest.Block{{Text: "read"}}
	model := pigtest.NewModel(read, read, read, []pigtest.Block{{Text: "the summary"}})
	h := open(t, model)
	longTurns(t, model, h)
	result, err := h.TransferModel(context.Background(), "turn_b", contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}, 2_000, "")
	if err != nil || result.Path != "compacted" {
		t.Fatalf("%+v %v", result, err)
	}
}

// A stopped transfer leaves the model as it was.
func TestAStoppedTransferKeepsTheModel(t *testing.T) {
	read := []pigtest.Block{{Text: "read"}}
	model := pigtest.NewModel(read, read, read, []pigtest.Block{{Text: "the summary"}})
	h := open(t, model)
	longTurns(t, model, h)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := h.TransferModel(ctx, "turn_b", contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "small-model", Thinking: contract.ThinkingLow}, 0, "")
	if err != nil || result.Path != "aborted" || h.session.Model().ID != "test-model" {
		t.Fatalf("%+v %v on %s", result, err, h.session.Model().ID)
	}
}

// The first request holds the sections in its system prompt; a change reaches the next turn as a context update and
// leaves the system prompt as it was, so the cached prefix holds.
func TestPromptSectionsChangeThroughAContextUpdate(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}})
	h := open(t, model)
	set := func(text string) {
		t.Helper()
		if err := h.SetPromptSections(context.Background(), []contract.ContextSection{{Key: contract.ContextGoal, Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	set("g1: first")
	start(t, h, "hi")
	set("g1: second")
	start(t, h, "again")
	requests := model.Requests()
	if len(requests) != 2 || !strings.Contains(string(requests[0].System), `<dyna_goal>\ng1: first\n</dyna_goal>`) || string(requests[1].System) != string(requests[0].System) {
		t.Fatalf("system prompts:\n%s\n%s", requests[0].System, requests[len(requests)-1].System)
	}
	var messages []string
	for _, message := range requests[1].Messages {
		messages = append(messages, string(message))
	}
	last := strings.Join(messages, "\n")
	if !strings.Contains(last, `[Context update]\nChanged section dyna_goal:`) || !strings.Contains(last, `-g1: first\n+g1: second`) {
		t.Fatalf("the messages: %s", last)
	}
}

// A worker opens beside the files of the sessions in its folder, and starts one of its own.
func TestANewSessionNeverContinuesTheNewestFile(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}})
	c := config(t, model, "")
	first, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	start(t, first, "remember one")
	defer first.Close()
	c.New = true
	second, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.SessionFile() == first.SessionFile() {
		t.Fatalf("both sessions write %s", first.SessionFile())
	}
	start(t, second, "and two")
	if messages := model.Requests()[1].Messages; len(messages) != 1 {
		t.Fatalf("the new session sent %d messages: %s", len(messages), messages)
	}
}

// A session compacts at the trigger it opens with, as a worker does at its profile's.
func TestAConversationOverTheOpeningTriggerIsCompacted(t *testing.T) {
	read := []pigtest.Block{{Text: "read"}}
	model := pigtest.NewModel(read, read, read, []pigtest.Block{{Text: "the summary"}}, []pigtest.Block{{Text: "after"}})
	c := config(t, model, "")
	c.CompactTokens = 2_000
	// Compaction keeps the latest 20,000 tokens by default, which is all this conversation holds.
	if err := os.WriteFile(filepath.Join(c.AgentDir, "settings.json"), []byte(`{"defaultProjectTrust":"always","compaction":{"keepRecentTokens":1000}}`), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	longTurns(t, model, h)
	start(t, h, "go on")
	if n := len(model.Requests()); n != 5 {
		t.Fatalf("%d requests: the conversation was not summarized before the next turn", n)
	}
}

// A session reads its models from the file it is given, so a worker's header reaches the route.
func TestModelsFileSetsTheHeadersOfEveryRequest(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "hello"}})
	c := config(t, model, "")
	data, err := os.ReadFile(filepath.Join(c.AgentDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var models struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(data, &models); err != nil {
		t.Fatal(err)
	}
	models.Providers["anthropic"]["headers"] = map[string]string{contract.WorkerHeader: "w1"}
	if data, err = json.Marshal(models); err != nil {
		t.Fatal(err)
	}
	c.ModelsFile = filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(c.ModelsFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "hi")
	if got := model.Requests()[0].Header.Get(contract.WorkerHeader); got != "w1" {
		t.Fatalf("the request carried %q", got)
	}
}

// A model that marks its effort mid-conversation is still asked for the session's effort at the top level, not "high".
func TestTheSessionsEffortIsTheTopLevelEffort(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}})
	c := config(t, model, "")
	c.Model.ID = "effort-model"
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "one")
	start(t, h, "two")
	request := model.Requests()[1]
	if !strings.Contains(string(request.Messages[len(request.Messages)-1]), `"output_config":{"effort":"low"}`) {
		t.Fatalf("no effort marker: %s", request.Messages[len(request.Messages)-1])
	}
	if string(request.OutputConfig) != `{"effort":"low"}` {
		t.Fatalf("output_config %s", request.OutputConfig)
	}
}

// openWith opens a session whose agent folder lists the packages.
func openWith(t *testing.T, model *pigtest.Model, notice func(string), packages []string, extensions ...extension.InlineExtension) *Harness {
	t.Helper()
	c := config(t, model, "")
	pigtest.Packages(t, c.AgentDir, packages...)
	c.Extensions, c.Notice = extensions, notice
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// lastMessage is the newest message of a request: after a tool call, its result.
func lastMessage(r pigtest.Request) string { return string(r.Messages[len(r.Messages)-1]) }

// A package's extension, skill and prompt template all reach the session.
func TestAPackageLoadsItsExtensionSkillAndPrompt(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "fixture_tool", Input: `{}`}}, []pigtest.Block{{Text: "done"}})
	h := openWith(t, model, nil, []string{pigtest.Package(t, pigtest.ToolExtension("fixture_tool", "from the package"))})
	start(t, h, "use the tool")
	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("%d requests", len(requests))
	}
	if last := lastMessage(requests[1]); !strings.Contains(last, "from the package") {
		t.Fatalf("the tool did not run: %s", last)
	}
	if system := string(requests[0].System); !strings.Contains(system, "fixture-skill") {
		t.Fatalf("the package's skill is not in the prompt: %s", system)
	}
	prompts := h.services.ResourceLoader().GetPrompts().Prompts
	if len(prompts) != 1 || prompts[0].Name != "fixture-prompt" {
		t.Fatalf("prompts %+v", prompts)
	}
}

// Node is a runtime only packages need, so a box without them starts none.
func TestABoxWithoutPackagesStartsNoNode(t *testing.T) {
	real, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	shims, log := t.TempDir(), filepath.Join(t.TempDir(), "starts")
	script := "#!/bin/sh\necho started >> " + log + "\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shims, "node"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	model := pigtest.NewModel([]pigtest.Block{{Text: "hello"}})
	start(t, openWith(t, model, nil, nil), "hi")
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("node started (%v)", err)
	}
	// The same shim sees the start of a box with a package, so the check above can fail.
	openWith(t, pigtest.NewModel(), nil, []string{pigtest.Package(t, pigtest.ToolExtension("fixture_tool", "x"))})
	if _, err := os.Stat(log); err != nil {
		t.Fatalf("a package started no node: %v", err)
	}
}

// Dyna's own extension loads first, so its tool of a name takes the place of a package's.
func TestDynasToolWinsAClashWithAPackage(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "clash", Input: `{}`}}, []pigtest.Block{{Text: "done"}})
	dyna := testTool("clash", extension.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "from dyna"}}})
	h := openWith(t, model, nil, []string{pigtest.Package(t, pigtest.ToolExtension("clash", "from the package"))}, dyna)
	start(t, h, "clash")
	last := lastMessage(model.Requests()[1])
	if !strings.Contains(last, "from dyna") || strings.Contains(last, "from the package") {
		t.Fatalf("result %s", last)
	}
}

// A package that cannot load is a notice, and the session runs without it and with the others.
func TestAPackageThatFailsToLoadIsANoticeAndTheSessionRuns(t *testing.T) {
	notices := make(chan string, 4)
	broken := pigtest.Package(t, `throw new Error("no good");`)
	working := pigtest.Package(t, pigtest.ToolExtension("fixture_tool", "from the package"))
	model := pigtest.NewModel([]pigtest.Block{{Tool: "fixture_tool", Input: `{}`}}, []pigtest.Block{{Text: "done"}})
	h := openWith(t, model, func(text string) { notices <- text }, []string{broken, working})
	result := start(t, h, "go")
	if result.Final != "done" {
		t.Fatalf("result %+v", result)
	}
	select {
	case text := <-notices:
		if !strings.Contains(text, broken) || !strings.Contains(text, "no good") {
			t.Fatalf("notice %q", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no notice")
	}
	if last := lastMessage(model.Requests()[1]); !strings.Contains(last, "from the package") {
		t.Fatalf("the working package's tool did not run: %s", last)
	}
}

// The engine's text is the whole head: it starts the system prompt, and PiG's own preamble, tools and rules sections are gone.
func TestTheSystemPromptStartsWithTheEnginesTextAndHasNoPigSections(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "ok"}})
	c := config(t, model, "")
	c.Instructions = "You are a Dyna agent. The rest of the text."
	// Files PiG would otherwise read: a repository's SYSTEM.md would replace the head, and an APPEND_SYSTEM.md would add to it.
	if err := os.MkdirAll(filepath.Join(c.Dir, ".pi"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(c.Dir, ".pi", "SYSTEM.md"), filepath.Join(c.Dir, ".pi", "APPEND_SYSTEM.md"), filepath.Join(c.AgentDir, "APPEND_SYSTEM.md")} {
		if err := os.WriteFile(file, []byte("FROM A FILE"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "hi")
	var blocks []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(model.Requests()[0].System, &blocks); err != nil || len(blocks) == 0 {
		t.Fatalf("system %s: %v", model.Requests()[0].System, err)
	}
	system := blocks[0].Text
	if !strings.HasPrefix(system, "You are a Dyna agent.") {
		t.Fatalf("the prompt starts: %.200s", system)
	}
	for _, gone := range []string{"<tools>", "<rules>", "expert coding assistant", "FROM A FILE"} {
		if strings.Contains(system, gone) {
			t.Fatalf("the prompt still holds %q: %s", gone, system)
		}
	}
}

// A session that exists already resumes with a new head. Its system prompt stays as its first request had it, so the cached prefix holds,
// and the head's change reaches the model as one context update.
func TestAResumedSessionGetsANewHeadAsOneContextUpdate(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}})
	c := config(t, model, "")
	c.Instructions = "You are ses_test. The old head."
	first, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	start(t, first, "hi")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	c.Instructions = "You are a Dyna agent. The new head."
	second, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	start(t, second, "again")
	requests := model.Requests()
	var messages []string
	for _, message := range requests[1].Messages {
		messages = append(messages, string(message))
	}
	last := strings.Join(messages, "\n")
	if n := strings.Count(last, "[Context update]"); n != 1 || !strings.Contains(last, `Changed section preamble:`) || !strings.Contains(last, `-You are ses_test. The old head.\n+You are a Dyna agent. The new head.`) {
		t.Fatalf("the messages: %s", last)
	}
	if !strings.Contains(string(requests[1].System), "The old head.") {
		t.Fatalf("the system prompt changed: %s", requests[1].System)
	}
}

// A worker whose final text a script rejects takes a second turn in the same session, which carries the first.
func TestASessionTakesASecondTurnAfterStartReturns(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "Done."}}, []pigtest.Block{{Text: `{"count": 3}`}})
	h := open(t, model)
	if first := start(t, h, "count them"); first.Final != "Done." {
		t.Fatalf("first turn %+v", first)
	}
	if second := start(t, h, "that was not JSON"); second.Final != `{"count": 3}` || second.Outcome != contract.TurnCompleted {
		t.Fatalf("second turn %+v", second)
	}
	if got := lastMessage(model.Requests()[1]); !strings.Contains(got, "that was not JSON") || !strings.Contains(string(model.Requests()[1].Messages[0]), "count them") {
		t.Fatalf("the second request %s", got)
	}
}

// Check the registry, not only the initial list of tools shown to the model:
// a deferred or nested call cannot be allowed to invoke native workspace tools.
func TestBareProviderKeepsOnlyTheToolsItRegisters(t *testing.T) {
	cfg := config(t, pigtest.NewModel(), "")
	cfg.Bare, cfg.SkipBuiltinTools = true, true
	cfg.Extensions = []extension.InlineExtension{testTool("remote", extension.AgentToolResult{})}
	h, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	tools := h.session.GetAllTools()
	if len(tools) != 1 || tools[0].Name != "remote" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
}

func TestWarmSessionGetsNewPreambleOnce(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "one"}}, []pigtest.Block{{Text: "two"}}, []pigtest.Block{{Text: "three"}})
	c := config(t, model, "")
	c.Instructions = "old rule"
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, head := range []string{"old rule", "new rule", "new rule"} {
		if err := h.SetPromptSections(t.Context(), []contract.ContextSection{{Key: contract.ContextPreamble, Text: head}}); err != nil {
			t.Fatal(err)
		}
		start(t, h, "next")
	}
	for i, req := range model.Requests() {
		messages, _ := json.Marshal(req.Messages)
		if !strings.Contains(string(req.System), "old rule") || strings.Contains(string(req.System), "new rule") || strings.Count(string(messages), `Changed section preamble:`) != min(i, 1) || (i > 0 && !strings.Contains(string(messages), `-old rule\n+new rule`)) {
			t.Fatalf("request %d: %s %s", i, req.System, messages)
		}
	}
}

func TestLoadedSkillsSurviveCompactionAndReopen(t *testing.T) {
	read := []pigtest.Block{{Text: "read"}}
	model := pigtest.NewModel(read, read, read, []pigtest.Block{{Text: "summary"}}, read, read, read, read)
	c := config(t, model, "")
	c.CompactTokens = 2000
	if err := os.WriteFile(filepath.Join(c.AgentDir, "settings.json"), []byte(`{"defaultProjectTrust":"always","compaction":{"keepRecentTokens":1000}}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded := []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "authorized skill marker"}}
	var calls atomic.Int32
	c.RestoreSkills = func(ctx context.Context) ([]contract.ContextSection, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded skill restore")
		}
		calls.Add(1)
		return loaded, nil
	}
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	longTurns(t, model, h)
	start(t, h, "after")
	reqs := model.Requests()
	if calls.Load() != 1 || len(reqs) != 5 || !strings.Contains(string(reqs[4].System), "authorized skill marker") {
		t.Fatalf("restore calls %d, requests %d, no skill in compacted head", calls.Load(), len(reqs))
	}
	if strings.Contains(string(reqs[0].System), "authorized skill marker") {
		t.Fatal("preloaded before compaction")
	}
	c.Resume = h.SessionFile()
	c.New = false
	c.CompactTokens = 0
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	resumed, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	for i, sections := range [][]contract.ContextSection{loaded, {{Key: contract.ContextLoadedSkills, Text: "current skill marker"}}, nil} {
		if err := resumed.SetPromptSections(t.Context(), sections); err != nil {
			t.Fatal(err)
		}
		start(t, resumed, "next")
		reqs = model.Requests()
		last := reqs[len(reqs)-1]
		var messages string
		for _, msg := range last.Messages {
			messages += string(msg)
		}
		if i == 0 && strings.Contains(messages, "authorized skill marker") || i == 1 && !strings.Contains(messages, "Changed section loaded_skills") || i == 2 && !strings.Contains(messages, "Removed section loaded_skills") {
			t.Fatalf("wrong loaded skill update on turn %d", i)
		}
	}
}
