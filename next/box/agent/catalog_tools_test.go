package agent

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Stock catalog models carry their own compatibility settings. Run through
// the actual models.json and provider, including compaction and transfer, to
// catch declarations added after PiG has frozen the five workspace tools.
func TestStockClaudeSendsOnlyWorkspaceTools(t *testing.T) {
	model := pigtest.NewModel()
	server := httptest.NewServer(model)
	defer server.Close()
	dir := t.TempDir()
	config, err := json.Marshal(modelsAt(server.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	opus := contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "claude-opus-4-8", Thinking: contract.ThinkingLow}
	tools, err := servePigTools(t.Context(), sessionTools(compute.New(nil).Bind(contract.ToolScope{}), nil, false), func() contract.TurnID { return "turn" })
	if err != nil {
		t.Fatal(err)
	}
	defer tools.Close()
	h, err := pig.Open(ctx, pig.Config{
		Dir: t.TempDir(), AgentDir: dir, SessionDir: filepath.Join(dir, "sessions"), Model: opus, New: true,
		Instructions: "You are a Dyna agent.", Bare: true, Tools: contract.CoreTools, SkipBuiltinTools: true,
		Servers: []acp.MCPServer{sandboxServer(tools)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var seq contract.DeliverySeq
	prompt := func(text string) {
		t.Helper()
		seq++
		result, err := h.Start(ctx, "turn", []contract.TurnInput{{Delivery: seq, Text: text}}, func() {})
		if err != nil || result.Outcome != contract.TurnCompleted {
			t.Fatalf("prompt %d: %+v, %v", seq, result, err)
		}
	}
	prompt(strings.Repeat("word ", 30_000))
	prompt(strings.Repeat("more ", 30_000))
	model.InputTokens = 80_000
	prompt("read this")
	model.InputTokens = 0
	if result, err := h.Compact(ctx, 1); err != nil || !result.Compacted {
		t.Fatalf("compact: %+v %v", result, err)
	}
	prompt("after compaction")
	sonnet := opus
	sonnet.ID = "claude-sonnet-4-6"
	for _, target := range []contract.ModelChoice{sonnet, opus} {
		if _, err := h.TransferModel(ctx, "transfer", target, 0, ""); err != nil {
			t.Fatal(err)
		}
		prompt("after transfer to " + target.ID)
	}
	// Check the raw request count too. requestTools normally discards PiG's
	// non-callable placeholder, but here even an inert sixth tool is a bug.
	requests := model.Requests()
	want := []string{opus.ID, opus.ID, opus.ID, opus.ID, opus.ID, sonnet.ID, opus.ID}
	if len(requests) != len(want) {
		t.Fatalf("got %d provider calls, want %d", len(requests), len(want))
	}
	for i, req := range requests {
		names := requestTools(t, req)
		if req.Model != want[i] || len(req.Tools) != 5 || !slices.Equal(names, []string{"bash", "edit", "job", "read", "write"}) {
			t.Errorf("request %d: %s sent %d tools %v, want %s with only five workspace tools", i, req.Model, len(req.Tools), names, want[i])
		}
	}
}

// Local sessions load package skills. A package tool must not become a sixth
// model declaration or replace one of the workspace operations.
func TestLocalPackageKeepsFiveToolContract(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "done"}})
	dir := pigtest.AgentDir(t, model, "")
	pigtest.Packages(t, dir, pigtest.Package(t, pigtest.ToolExtension("fixture_tool", "from the package")))
	tools, err := servePigTools(t.Context(), sessionTools(compute.New(nil).Bind(contract.ToolScope{}), nil, false), func() contract.TurnID { return "turn" })
	if err != nil {
		t.Fatal(err)
	}
	defer tools.Close()
	h, err := pig.Open(t.Context(), pig.Config{
		Dir: t.TempDir(), AgentDir: dir, SessionDir: filepath.Join(dir, "sessions"),
		Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model"}, New: true,
		Instructions: "Dyna session", Tools: contract.CoreTools, SkipBuiltinTools: true,
		Servers: []acp.MCPServer{sandboxServer(tools)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Start(t.Context(), "turn", []contract.TurnInput{{Text: "hello"}}, func() {}); err != nil {
		t.Fatal(err)
	}
	req := model.Requests()[0]
	if got := requestTools(t, req); !slices.Equal(got, []string{"bash", "edit", "job", "read", "write"}) || !strings.Contains(string(req.System), "fixture-skill") {
		t.Fatalf("package caption or tools: %v, system %q", got, req.System)
	}
}
