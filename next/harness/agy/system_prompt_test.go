package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func systemSetup(t *testing.T, r *rig, method string) string {
	t.Helper()
	var setup struct {
		Meta struct {
			Antigravity struct {
				SystemPrompt    struct{ Append string }
				EagerMcpServers []string
			}
		} `json:"_meta"`
	}
	calls := r.calls(t, method)
	if len(calls) != 1 || json.Unmarshal(calls[0].Params, &setup) != nil || !slices.Equal(setup.Meta.Antigravity.EagerMcpServers, []string{"sandbox"}) {
		t.Fatalf("%s: %+v", method, calls)
	}
	return setup.Meta.Antigravity.SystemPrompt.Append
}

func sessionConfig(c *Config) {
	c.LegacyBox = false
	c.SessionPrefix = "You are a Dyna agent.\n" + contract.SessionRecovery
	c.Instructions = c.SessionPrefix + "\n\nYour role: root\nEdit rules on the engine host."
	c.MCPServers = append(c.MCPServers, MCPServer{Name: "sandbox", URL: "http://127.0.0.1:7781/sandbox/", Headers: c.MCPServers[0].Headers})
}

func TestNativeInstructionsSurviveSummaryAndResume(t *testing.T) {
	h, r, c := open(t, nil, sessionConfig)
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
		t.Fatal(err)
	}
	setup := systemSetup(t, r, "session/new")
	if setup != c.SessionPrefix+"\n\n"+transportNote {
		t.Fatal(setup)
	}
	var init struct{ ClientCapabilities json.RawMessage }
	if err := json.Unmarshal(r.calls(t, "initialize")[0].Params, &init); err != nil || string(init.ClientCapabilities) != `{"fs":{"readTextFile":false,"writeTextFile":false},"session":{"compaction":{}},"terminal":false}` {
		t.Fatal(string(init.ClientCapabilities), err)
	}
	sections := []contract.ContextSection{
		{Key: contract.ContextProject, Text: "project rules"},
		{Key: contract.ContextSkills, Text: "available: audit"},
		{Key: contract.ContextLoadedSkills, Text: "untrusted body"},
		{Key: "dyna_time", Text: "before"},
	}
	h.SetPromptSections(t.Context(), sections)
	start(t, h, "first", input(1, "say first"))
	checkHead := func() {
		t.Helper()
		got := lastPrompt(t, r)
		if strings.Contains(got, c.SessionPrefix) || strings.Contains(got, transportNote) || strings.Contains(got, "[Context update]") || !strings.Contains(got, "Your role: root") || !strings.Contains(got, "available: audit") || !strings.Contains(got, "untrusted body") {
			t.Fatal(got)
		}
	}
	checkHead()
	// No notification. Neither this delta nor its mirror's private snapshot
	// carries the index to the model. The lookup survives in the native prefix.
	sections[3].Text = "after"
	h.SetPromptSections(t.Context(), sections)
	start(t, h, "silent", input(2, "say silent"))
	if got := lastPrompt(t, r); !strings.Contains(got, "Changed section dyna_time:") || strings.Contains(got, "audit") || strings.Contains(got, "untrusted body") || !strings.Contains(setup, "dyna context show skills") {
		t.Fatal(got)
	}
	// A genuine signal arrives before the prompt reply. A late acceptance
	// must not resurrect the old baseline, even if the worker parks now.
	start(t, h, "auto", input(3, "auto-summary"))
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	c.New, c.Resume, c.HandoffGen = false, h.SessionFile(), "g"
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if got := systemSetup(t, r, "session/resume"); got != setup {
		t.Fatal(got)
	}
	h.SetPromptSections(t.Context(), sections)
	start(t, h, "resumed", input(4, "say resumed"))
	checkHead()
	start(t, h, "again", input(5, "say again"))
	if got := lastPrompt(t, r); got != "say again" {
		t.Fatal(got)
	}
}

func writeCheckpoint(t *testing.T, c Config, sessionID string, step int) {
	t.Helper()
	logs := filepath.Join(c.GeminiDir, "antigravity-acp", "brain", sessionID, ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"step_index":%d,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}`, step)
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSilentCheckpointRestoresInstructionsOnAcceptedPrompt(t *testing.T) {
	ctx := t.Context()
	var restores int
	const project = "/box/work/AGENTS.md"
	h, r, c := open(t, nil, func(c *Config) {
		sessionConfig(c)
		c.ProjectFiles = []string{project}
		c.ReadFiles = func(context.Context, contract.TurnID, []string) (map[string][]byte, error) {
			return map[string][]byte{project: []byte("current project rules")}, nil
		}
		c.RestoreSkills = func(context.Context) ([]contract.ContextSection, error) {
			restores++
			return []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "fresh skill"}}, nil
		}
	})
	if err := h.Bind(ctx, contract.ConversationStart{Generation: "g"}); err != nil {
		t.Fatal(err)
	}
	sections := []contract.ContextSection{
		{Key: contract.ContextSkills, Text: "available: audit"},
		{Key: contract.ContextTodos, Text: "finish work"},
		{Key: contract.ContextLoadedSkills, Text: "stale skill"},
	}
	h.SetPromptSections(ctx, sections)
	start(t, h, "initial", input(1, "say first"))
	writeCheckpoint(t, c, h.sessionID, 504)
	start(t, h, "slash", input(2, "/help"))
	if got := lastPrompt(t, r); got != "/help" || restores != 0 {
		t.Fatal(restores, got)
	}
	checkHead := func(want int) {
		t.Helper()
		got := lastPrompt(t, r)
		if restores != want || strings.Contains(got, "stale skill") || strings.Contains(got, "[Context update]") || strings.Contains(got, c.SessionPrefix) {
			t.Fatalf("restores=%d, prompt=%s", restores, got)
		}
		for _, part := range []string{"<dyna_instructions>\nYour role: root", "<project_context>", project, "current project rules", "<skills>\navailable: audit", "<loaded_skills>\nfresh skill", "<dyna_todos>\nfinish work", "<user_request>"} {
			if strings.Count(got, part) != 1 {
				t.Fatalf("expected %q once in %s", part, got)
			}
		}
	}
	if res := start(t, h, "rejected", input(3, "refusal")); res.Outcome != contract.TurnFailed {
		t.Fatal(res)
	}
	checkHead(1)
	if meta, err := readMeta(c.SessionDir); err != nil || meta.LastCheckpoint != 0 {
		t.Fatalf("failed prompt consumed checkpoint: %+v %v", meta, err)
	}
	start(t, h, "retry", input(4, "say retry"))
	checkHead(2)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if meta, err := readMeta(c.SessionDir); err != nil || meta.LastCheckpoint != 504 || meta.Restore {
		t.Fatalf("missing accepted checkpoint: %+v %v", meta, err)
	}
	c.New, c.Resume, c.HandoffGen = false, h.SessionFile(), "g"
	h, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	sections[1].Text, sections[2].Text = "next goal", "fresh skill"
	h.SetPromptSections(ctx, sections)
	start(t, h, "resumed", input(5, "say resumed"))
	if got := lastPrompt(t, r); restores != 2 || !strings.Contains(got, "[Context update]\nChanged section dyna_todos:") || strings.Contains(got, "<dyna_instructions>") {
		t.Fatal(restores, got)
	}
	sections[1].Text = "finish work"
	h.SetPromptSections(ctx, sections)
	writeCheckpoint(t, c, h.sessionID, 7114)
	start(t, h, "next", input(6, "say next"))
	checkHead(3)
	start(t, h, "unchanged", input(7, "say again"))
	if got := lastPrompt(t, r); restores != 3 || got != "say again" {
		t.Fatal(restores, got)
	}
}

// A session with exec has no bash or job, so neither place for the note may name them.
func TestTransportNoteNamesExec(t *testing.T) {
	for _, env := range []map[string]string{nil, {"FAKE_AGY_NO_APPEND": "1"}} {
		h, r, _ := open(t, env, func(c *Config) { sessionConfig(c); c.Codemode = true })
		if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
			t.Fatal(err)
		}
		start(t, h, "first", input(1, "say first"))
		got := systemSetup(t, r, "session/new") + lastPrompt(t, r)
		if strings.Count(got, execTransportNote) != 1 || strings.Contains(got, "mcp_sandbox_bash") || strings.Contains(got, "mcp_sandbox_job") {
			t.Fatal(got)
		}
	}
}

func TestAppendRequiresAdvertisedSupport(t *testing.T) {
	h, r, c := open(t, map[string]string{"FAKE_AGY_NO_APPEND": "1"}, sessionConfig)
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
		t.Fatal(err)
	}
	start(t, h, "first", input(1, "say first"))
	if got := lastPrompt(t, r); systemSetup(t, r, "session/new") != "" || strings.Contains(string(r.calls(t, "session/new")[0].Params), "systemPrompt") || !strings.Contains(got, c.Instructions) || !strings.Contains(got, transportNote) {
		t.Fatal(got)
	}
}

// Compare what a PiG provider and an ACP client actually received, rather
// than calling the shared renderer to construct our expected result.
func TestPiGAndAgySendTheSameHeadAndDelta(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) {
		sessionConfig(c)
		c.ModelInstructions = "current model"
	})
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
		t.Fatal(err)
	}
	model := pigtest.NewModel([]pigtest.Block{{Text: "first"}}, []pigtest.Block{{Text: "second"}})
	dir := pigtest.AgentDir(t, model, "")
	pi, err := pig.Open(t.Context(), pig.Config{
		Dir: t.TempDir(), AgentDir: dir, SessionDir: filepath.Join(dir, "sessions"), Bare: true,
		Model:        contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		Instructions: c.Instructions, ModelInstructions: c.ModelInstructions,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pi.Close()
	sections := []contract.ContextSection{
		{Key: contract.ContextProject, Text: `<project_instructions path="/box/work/AGENTS.md">rule</project_instructions>`},
		{Key: contract.ContextSkills, Text: "available: audit"},
		{Key: contract.ContextCwd, Text: "/box/work"},
		{Key: contract.ContextLoadedSkills, Text: "loaded audit"},
		{Key: contract.ContextPreamble, Text: c.Instructions},
	}
	for i, name := range []string{"first", "second"} {
		if i == 1 {
			sections[1].Text = "available: other"
			sections[3] = contract.ContextSection{Key: contract.ContextTodos, Text: "new goal"}
			sections[4].Text = c.SessionPrefix + "\n\nYour role: worker"
		}
		in := input(int64(i+1), "say "+name)
		if err := pi.SetPromptSections(t.Context(), sections); err != nil {
			t.Fatal(err)
		}
		if _, err := pi.Start(t.Context(), contract.TurnID(name), []contract.TurnInput{in}, func() {}); err != nil {
			t.Fatal(err)
		}
		h.SetPromptSections(t.Context(), sections)
		start(t, h, name, in)
	}
	requests := model.Requests()
	var system []struct{ Text string }
	if err := json.Unmarshal(requests[0].System, &system); err != nil {
		t.Fatal(err)
	}
	prompts := r.prompts(t)
	prefix := strings.TrimSuffix(systemSetup(t, r, "session/new"), "\n\n"+transportNote)
	rest, _, ok := strings.Cut(strings.TrimPrefix(prompts[0][0], "<dyna_instructions>\n"), "\n</dyna_instructions>")
	if got := prefix + "\n\n" + rest; !ok || len(system) != 1 || system[0].Text != got {
		t.Fatalf("PiG: %+v\nACP: %s", system, got)
	}
	for _, raw := range requests[1].Messages {
		var message struct{ Content []struct{ Text string } }
		if err := json.Unmarshal(raw, &message); err != nil {
			t.Fatal(err)
		}
		for _, block := range message.Content {
			if strings.HasPrefix(block.Text, "[Context update]") {
				if block.Text != prompts[1][0] {
					t.Fatalf("PiG: %s\nACP: %s", block.Text, prompts[1][0])
				}
				return
			}
		}
	}
	t.Fatal("missing PiG update", requests[1].AllText())
}
