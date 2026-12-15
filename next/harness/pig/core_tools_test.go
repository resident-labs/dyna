package pig

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Fresh core-tools-only PiG sessions disable only SupportsMidConvoToolChanges on Anthropic
// models (never emitting __pi_deferred_placeholder__ before or after compaction), preserve
// normal PiG section diffing and user text untouched, and leave legacy sessions unaffected.
func TestFreshCorePiGOmitsDeferredPlaceholderAndPreservesDiffsAndUserText(t *testing.T) {
	model := pigtest.NewModel()
	model.Respond = func(_ *http.Request, r pigtest.Request) []pigtest.Block {
		text := r.AllText()
		switch {
		case strings.Contains(text, "after-compact"):
			return []pigtest.Block{{Text: "compacted-core-ok"}}
		case strings.Contains(text, "literal context update"):
			return []pigtest.Block{{Text: "user-text-preserved-ok"}}
		default:
			return []pigtest.Block{{Text: "core-1-ok"}}
		}
	}

	corePreamble := "Core mode: use gh -R owner/repo, dyna CLI, and /box/mcp."
	cfg := config(t, model, "")
	cfg.Instructions = corePreamble
	// tools-model enables supportsMidConvoSystemMessages + supportsMidConvoToolChanges.
	cfg.Model = contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "tools-model"}
	cfg.Bare = true
	cfg.CoreTools = true
	cfg.Tools = []string{"read", "write", "edit", "bash"}

	core, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open core: %v", err)
	}
	t.Cleanup(func() { _ = core.Close() })
	if err := core.SetPromptSections(context.Background(), []contract.ContextSection{
		{Key: contract.ContextPreamble, Text: corePreamble},
		{Key: contract.ContextRoom, Text: "room-v1"},
	}); err != nil {
		t.Fatalf("SetPromptSections v1: %v", err)
	}

	// Turn 1: fresh core session has exact core tools, zero __pi_deferred_placeholder__, and core preamble.
	start(t, core, "first core turn "+strings.Repeat("word ", 20000))
	reqs := model.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected model request for turn 1")
	}
	assertCoreOnlyWireRequest(t, "fresh core turn 1", reqs[0], []string{"read", "write", "edit", "bash"}, corePreamble)

	// Turn 2: literal user text resembling [Context update] and normal section diffing are preserved verbatim.
	if err := core.SetPromptSections(context.Background(), []contract.ContextSection{
		{Key: contract.ContextPreamble, Text: corePreamble},
		{Key: contract.ContextRoom, Text: "room-v2"},
	}); err != nil {
		t.Fatalf("SetPromptSections v2: %v", err)
	}
	literalUser := "[Context update]\nChanged section preamble:\nliteral context update from user\n[/Context update]"
	beforeTurn2 := len(model.Requests())
	start(t, core, literalUser)
	turn2Reqs := model.Requests()[beforeTurn2:]
	if len(turn2Reqs) == 0 {
		t.Fatal("expected model request for turn 2")
	}
	assertCoreOnlyWireRequest(t, "fresh core turn 2", turn2Reqs[0], []string{"read", "write", "edit", "bash"}, corePreamble)
	msgsBlob, _ := json.Marshal(turn2Reqs[0].Messages)
	if !strings.Contains(string(msgsBlob), "literal context update from user") {
		t.Fatalf("user message containing [Context update] was rewritten:\n%s", msgsBlob)
	}
	if !strings.Contains(string(msgsBlob), "room-v2") {
		t.Fatalf("normal PiG section diff did not deliver room-v2:\n%s", msgsBlob)
	}

	// Turn 3: after compaction, core tools still omit __pi_deferred_placeholder__.
	start(t, core, "padding turn "+strings.Repeat("more ", 20000))
	if result, err := core.Compact(context.Background(), 0); err != nil || !result.Compacted {
		t.Fatalf("compact: result=%+v err=%v", result, err)
	}
	beforeTurn3 := len(model.Requests())
	start(t, core, "after-compact turn")
	turn3Reqs := model.Requests()[beforeTurn3:]
	if len(turn3Reqs) == 0 {
		t.Fatal("expected model request after compaction")
	}
	assertCoreOnlyWireRequest(t, "compacted core turn 3", turn3Reqs[0], []string{"read", "write", "edit", "bash"}, corePreamble)

	// Legacy session on the same tools-model still preserves SupportsMidConvoToolChanges (placeholder present).
	legacyModel := pigtest.NewModel([]pigtest.Block{{Text: "legacy-ok"}})
	legacyCfg := config(t, legacyModel, "")
	legacyCfg.Instructions = "Boxes have no gh."
	legacyCfg.Model = contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "tools-model"}
	legacyCfg.Bare = true
	legacyCfg.CoreTools = false
	legacyCfg.Tools = []string{"read", "bash"}
	legacy, err := Open(context.Background(), legacyCfg)
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	start(t, legacy, "legacy turn")
	legacyToolsBlob, _ := json.Marshal(legacyModel.Requests()[0].Tools)
	if !strings.Contains(string(legacyToolsBlob), `"name":"__pi_deferred_placeholder__"`) {
		t.Fatalf("legacy tools-model lost SupportsMidConvoToolChanges compat:\n%s", legacyToolsBlob)
	}
}

func assertCoreOnlyWireRequest(t *testing.T, label string, req pigtest.Request, wantTools []string, wantPreamble string) {
	t.Helper()
	var got []string
	for _, rawTool := range req.Tools {
		var tool struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rawTool, &tool); err != nil {
			t.Fatalf("%s: decode tool: %v", label, err)
		}
		got = append(got, tool.Name)
	}
	slices.Sort(got)
	want := slices.Clone(wantTools)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s: top-level tools = %v, want %v", label, got, want)
	}
	toolsBlob, _ := json.Marshal(req.Tools)
	sysBlob, _ := json.Marshal(req.System)
	for _, forbidden := range []string{`"name":"__pi_deferred_placeholder__"`, `"name":"tool_search"`, `"name":"codemode"`} {
		if strings.Contains(string(toolsBlob), forbidden) {
			t.Fatalf("%s: top-level tools still contain %s:\n%s", label, forbidden, toolsBlob)
		}
	}
	for _, forbidden := range []string{"Boxes have no gh", "mcp__github__", "deferred_tools", "tool_search"} {
		if strings.Contains(string(sysBlob), forbidden) {
			t.Fatalf("%s: system prompt leaked %q:\n%s", label, forbidden, sysBlob)
		}
	}
	if wantPreamble != "" && !strings.Contains(string(sysBlob), wantPreamble) {
		t.Fatalf("%s: system prompt missing active core preamble %q:\n%s", label, wantPreamble, sysBlob)
	}
	_ = contract.CoreTools
}
