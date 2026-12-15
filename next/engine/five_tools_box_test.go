//go:build linux

package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// oneModel gives every profile one model.
type oneModel struct {
	fakeProfiles
	choice contract.ModelChoice
}

func (m oneModel) Model(contract.ProfileName) (contract.ModelChoice, []string, error) {
	return m.choice, []string{m.choice.ID}, nil
}

func TestFiveToolsInARealBox(t *testing.T) {
	for _, model := range []contract.ModelChoice{
		{Provider: contract.ModelProviderAnthropic, ID: "claude-opus-5-5", Thinking: contract.ThinkingLow},
		{Provider: contract.ModelProviderAnthropic, ID: "claude-sonnet-5", Thinking: contract.ThinkingLow},
		{Provider: contract.ModelProviderOpenAI, ID: "gpt-6.1-sol", Thinking: contract.ThinkingLow},
		{Provider: contract.ModelProviderOpenAI, ID: "gpt-6.1-terra", Thinking: contract.ThinkingLow},
	} {
		t.Run(model.ID, func(t *testing.T) { fiveToolsIn(t, model) })
	}
}

func fiveToolsIn(t *testing.T, model contract.ModelChoice) {
	provider := &toolUpstream{tools: map[string][]crewTool{}}
	b := newToolBox(t, oneModel{choice: model}, provider)
	provider.tools["task-list"] = []crewTool{{"bash", toolInput("command", "dyna session list --json")}}
	provider.tools["task-post"] = []crewTool{{"bash", toolInput("command", "dyna post --end-turn 'the last word'")}}
	b.start(t)
	result := provider.lastOf(b.task(t, "task-list"))
	if result.IsError || !strings.Contains(result.Text, string(b.session)) {
		t.Fatalf("list sessions: %+v", result)
	}
	names := provider.declared()
	slices.Sort(names)
	if !slices.Equal(names, []string{"bash", "edit", "job", "read", "write"}) || strings.Contains(provider.firstBody(), "<deferred_tools>") {
		t.Fatalf("declarations: %v", names)
	}
	before := provider.count()
	b.task(t, "task-post")
	if got := provider.count() - before; got != 1 {
		t.Fatalf("a post with --end-turn took %d requests", got)
	}
}
