package vibe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestVibeSameHomeModeTransitionSendsWholePreambleBothDirections(t *testing.T) {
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
			savedMode:   "",
			savedText:   "Boxes have no gh. Use mcp__github__ and tool_search.",
			targetCore:  true,
			targetInstr: "Core instructions: use gh and /box/mcp.",
			forbidden:   []string{"-Boxes have no gh", "Boxes have no gh", "tool_search", "mcp__github__", "Changed section preamble:"},
			required:    []string{"New section preamble:", "Core instructions: use gh and /box/mcp."},
		},
		{
			name:        "core to legacy",
			savedMode:   contract.ToolModeCore,
			savedText:   "Core instructions: use gh and /box/mcp.",
			targetCore:  false,
			targetInstr: "Legacy instructions: Boxes have no gh.",
			forbidden:   []string{"-Core instructions", "Changed section preamble:"},
			required:    []string{"New section preamble:", "Legacy instructions: Boxes have no gh."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			sessionDir := t.TempDir()
			vibeHome := filepath.Join(home, "vibe")
			if err := os.MkdirAll(filepath.Join(vibeHome, "agents"), 0o700); err != nil {
				t.Fatal(err)
			}
			envSrc := filepath.Join(t.TempDir(), ".env")
			authSrc := filepath.Join(t.TempDir(), "auth_mechanism.json")
			if err := os.WriteFile(envSrc, []byte("MISTRAL_API_KEY=x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(authSrc, []byte(`{"mode":"api"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vibeHome, ".env"), []byte("MISTRAL_API_KEY=x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vibeHome, "auth_mechanism.json"), []byte(`{"mode":"api"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			mirror := filepath.Join(sessionDir, "vibe.jsonl")
			if err := os.WriteFile(mirror, []byte(`{"type":"session"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			meta := metadata{
				ID:         "vibe-sess-1",
				Generation: "gen-1",
				ToolMode:   tc.savedMode,
				Baseline: map[string]string{
					string(contract.ContextPreamble): tc.savedText,
					string(contract.ContextRoom):     "room-preserved",
				},
			}
			data, err := json.Marshal(meta)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sessionDir, "vibe-session.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}

			h, err := Prepare(Config{
				Binary:       "/bin/true",
				Proxy:        "127.0.0.1:9000",
				Home:         home,
				EnvFile:      envSrc,
				AuthFile:     authSrc,
				Dir:          t.TempDir(),
				SessionDir:   sessionDir,
				Generation:   "gen-1",
				Resume:       mirror,
				Model:        contract.ModelChoice{Provider: contract.ModelProviderMistral, ID: "devstral"},
				Instructions: tc.targetInstr,
				CoreTools:    tc.targetCore,
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if h.session != "vibe-sess-1" {
				t.Fatalf("native session id lost: %q", h.session)
			}
			if h.baseline[string(contract.ContextRoom)] != "room-preserved" {
				t.Fatalf("unchanged room baseline lost: %+v", h.baseline)
			}
			if err := h.SetPromptSections(t.Context(), []contract.ContextSection{
				{Key: contract.ContextRoom, Text: "room-preserved"},
				{Key: contract.ContextPreamble, Text: tc.targetInstr},
			}); err != nil {
				t.Fatalf("SetPromptSections: %v", err)
			}
			var out strings.Builder
			h.writeContext(&out, h.context())
			rendered := out.String()
			for _, f := range tc.forbidden {
				if strings.Contains(rendered, f) {
					t.Fatalf("vibe context leaked %q:\n%s", f, rendered)
				}
			}
			for _, want := range tc.required {
				if !strings.Contains(rendered, want) {
					t.Fatalf("vibe context missing %q:\n%s", want, rendered)
				}
			}
			if strings.Contains(rendered, "room-preserved") {
				t.Fatalf("unchanged room section unexpectedly re-sent:\n%s", rendered)
			}
		})
	}
}
