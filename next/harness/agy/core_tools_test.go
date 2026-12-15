package agy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestCoreToolsPreambleAndHookOmitToolSearchAndLegacyMCP(t *testing.T) {
	h := &Harness{cfg: Config{
		Instructions: "base instructions",
		CoreTools:    true,
		SearchWeb:    true,
	}}
	got := h.preamble()
	for _, forbidden := range []string{"tool_search", "github_help", `{"action":"help"}`, "SERVER/TOOL.json", "mcp/SERVER", "call_mcp_tool"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("core preamble leaked legacy guidance %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{"mcp_sandbox_read", "mcp_sandbox_write", "mcp_sandbox_edit", "mcp_sandbox_bash", "mcp_sandbox_job", "dyna question ask", "search_web", "/box/mcp/search"} {
		if !strings.Contains(got, want) {
			t.Fatalf("core preamble missing %q:\n%s", want, got)
		}
	}

	// Environment strips ambient CoreToolsEnv so workers cannot inherit it accidentally.
	t.Setenv(CoreToolsEnv, "1")
	if slices.Contains(Environment(os.Environ(), "/gd", "/tmp/x", ""), CoreToolsEnv+"=1") {
		t.Fatalf("Environment did not drop ambient %s", CoreToolsEnv)
	}

	// Core hook denial must not mention tool_search or call_mcp_tool, even when a workflow
	// agent also has a dyna server (len(allowedServers) == 2).
	for _, allowed := range [][]string{{"sandbox"}, {"sandbox", "dyna"}} {
		decision := EvaluateHookInput([]byte(`{"name":"read_file","args":{"Path":"/box/work/a.go"}}`), allowed)
		if decision.Decision != "deny" {
			t.Fatalf("allowed=%v decision = %+v, want deny", allowed, decision)
		}
		if strings.Contains(decision.Reason, "tool_search") || strings.Contains(decision.Reason, "call_mcp_tool") {
			t.Fatalf("allowed=%v core hook denial leaked legacy guidance: %q", allowed, decision.Reason)
		}
		if !strings.Contains(decision.Reason, "mcp_sandbox_read") {
			t.Fatalf("allowed=%v core hook denial missing eager mcp_sandbox_read hint: %q", allowed, decision.Reason)
		}
	}
}

func TestAgySameHomeModeTransitionSendsWholePreambleBothDirections(t *testing.T) {
	for _, tc := range []struct {
		name        string
		savedMode   contract.ToolMode
		savedText   string
		targetCore  bool
		targetInstr string
		forbidden   []string
		required    []string
	}{
		{
			name:        "legacy to core",
			savedMode:   "", // pre-cutover metadata has no toolMode field
			savedText:   "Boxes have no gh. Use mcp__github__ and tool_search.",
			targetCore:  true,
			targetInstr: "Core instructions: use gh and /box/mcp.",
			forbidden:   []string{"-Boxes have no gh", "Boxes have no gh", "tool_search", "mcp__github__", "Changed section preamble:"},
			required:    []string{"New section preamble:", "Core instructions: use gh and /box/mcp.", "mcp_sandbox_bash"},
		},
		{
			name:        "core to legacy",
			savedMode:   contract.ToolModeCore,
			savedText:   "Core instructions: use gh and /box/mcp and mcp_sandbox_bash.",
			targetCore:  false,
			targetInstr: "Legacy instructions: Boxes have no gh.",
			forbidden:   []string{"-Core instructions", "-mcp_sandbox_bash", "Changed section preamble:"},
			required:    []string{"New section preamble:", "Legacy instructions: Boxes have no gh.", "tool_search"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionDir := t.TempDir()
			mirrorPath := filepath.Join(sessionDir, "agy-1.jsonl")
			if err := os.WriteFile(mirrorPath, []byte(`{"type":"session"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			meta := sessionMeta{
				SessionID: "native-sess-1",
				Mirror:    "agy-1.jsonl",
				Gen:       "gen-1",
				Status:    handoffAccepted,
				ToolMode:  tc.savedMode,
				Sections: map[string]string{
					string(contract.ContextPreamble): tc.savedText,
					string(contract.ContextRoom):     "room-state-preserved",
				},
			}
			if err := writeMeta(sessionDir, meta); err != nil {
				t.Fatal(err)
			}
			h, err := Prepare(Config{
				Binary:       "/bin/true",
				GeminiDir:    t.TempDir(),
				Dir:          t.TempDir(),
				SessionDir:   sessionDir,
				Resume:       mirrorPath,
				HandoffGen:   "gen-1",
				CoreTools:    tc.targetCore,
				Instructions: tc.targetInstr,
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if h.sessionID != "native-sess-1" {
				t.Fatalf("native sessionID lost: %q", h.sessionID)
			}
			if h.told.context[string(contract.ContextRoom)] != "room-state-preserved" {
				t.Fatalf("unchanged room section lost: %+v", h.told.context)
			}
			if err := h.SetPromptSections(t.Context(), []contract.ContextSection{
				{Key: contract.ContextRoom, Text: "room-state-preserved"},
				{Key: contract.ContextPreamble, Text: tc.targetInstr},
			}); err != nil {
				t.Fatalf("SetPromptSections: %v", err)
			}
			blocks, _, commit, _, err := h.promptBlocks(&turn{id: "t1", readCtx: t.Context()}, []contract.TurnInput{{Text: "hello"}}, &process{}, false)
			if err != nil {
				t.Fatalf("promptBlocks: %v", err)
			}
			var combined strings.Builder
			for _, b := range blocks {
				if text, ok := b["text"].(string); ok {
					combined.WriteString(text)
					combined.WriteByte('\n')
				}
			}
			rendered := combined.String()
			for _, f := range tc.forbidden {
				if strings.Contains(rendered, f) {
					t.Fatalf("rendered prompt leaked %q:\n%s", f, rendered)
				}
			}
			for _, want := range tc.required {
				if !strings.Contains(rendered, want) {
					t.Fatalf("rendered prompt missing %q:\n%s", want, rendered)
				}
			}
			// Unchanged dyna_room section must not be re-sent as a diff or new section.
			if strings.Contains(rendered, "room-state-preserved") {
				t.Fatalf("unchanged room section unexpectedly re-sent:\n%s", rendered)
			}
			// Committing the prompt must persist the new toolMode.
			h.mu.Lock()
			commit(false)
			h.mu.Unlock()
			saved, err := readMeta(sessionDir)
			if err != nil {
				t.Fatalf("readMeta: %v", err)
			}
			wantMode := contract.ToolModeLegacy
			if tc.targetCore {
				wantMode = contract.ToolModeCore
			}
			if saved.ToolMode != wantMode {
				t.Fatalf("saved ToolMode = %q, want %q", saved.ToolMode, wantMode)
			}
		})
	}
}
