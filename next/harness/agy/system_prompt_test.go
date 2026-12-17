package agy

import (
	"encoding/json"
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
	c.SessionPrefix = "You are a Dyna agent.\nAfter a summary, run dyna context show skills."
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

func TestSearchWebSectionAppearsOnlyWhenGranted(t *testing.T) {
	for _, granted := range []bool{false, true} {
		name := "denied"
		if granted {
			name = "granted"
		}
		t.Run(name, func(t *testing.T) {
			h, r, _ := open(t, nil, func(c *Config) {
				sessionConfig(c)
				c.SearchWeb = granted
			})
			if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
				t.Fatal(err)
			}
			start(t, h, "first", input(1, "say first"))
			got := lastPrompt(t, r)
			hasSection := strings.Contains(got, "# Web search") && strings.Contains(got, "ordinary Antigravity sessions only") && strings.Contains(got, "/box/mcp/dyna/tools/web_search")
			if hasSection != granted {
				t.Fatalf("SearchWeb=%v: prompt Web search section mismatch:\n%s", granted, got)
			}
			if !granted && strings.Contains(got, "search_web") {
				t.Fatalf("SearchWeb=false leaked search_web guidance:\n%s", got)
			}
		})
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
			sections[3] = contract.ContextSection{Key: contract.ContextGoal, Text: "new goal"}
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
