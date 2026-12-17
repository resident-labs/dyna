package prompt

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestCoreToolsPromptOmitsLegacyMCPAndGuidesCLIAndMCPFS(t *testing.T) {
	for _, tc := range []struct {
		name      string
		harness   contract.Harness
		wantReply string
	}{
		{"pig", contract.HarnessPig, "dyna post --end-turn"},
		{"agy", contract.HarnessAgy, "dyna post (without --end-turn)"},
		{"vibe", contract.HarnessVibe, "dyna post (without --end-turn)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := Session(Vars{
				Role:    Worker,
				Name:    "neon",
				ID:      "ses_1",
				Room:    "dyna",
				RoomID:  "room_1",
				Parent:  "root",
				Harness: tc.harness,
			})
			for _, forbidden := range []string{"Boxes have no gh", "mcp__github__", "tool_search", "Use loaded tools while available", "dyna web search"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("%s core prompt leaked legacy text %q", tc.name, forbidden)
				}
			}
			for _, want := range []string{"dyna --help", "dyna commands", "dyna search", "/box/mcp/dyna/tools/web_search", "gh -R owner/repo", "/box/mcp/search", tc.wantReply} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s core prompt missing %q", tc.name, want)
				}
			}
			hasAgyWeb := strings.Contains(text, "# Web search") && strings.Contains(text, "`search_web`")
			if hasAgyWeb != (tc.harness == contract.HarnessAgy) {
				t.Fatalf("%s AGY Web search section = %v, want %v", tc.name, hasAgyWeb, tc.harness == contract.HarnessAgy)
			}
		})
	}
	if strings.Contains(SessionPrefix, "search_web") {
		t.Fatal("SessionPrefix must not carry AGY-specific search_web guidance")
	}
}

func TestCoreAgentGuidesFilesystemWebSearchAndCommands(t *testing.T) {
	for _, want := range []string{"/box/mcp/dyna/tools/web_search", "dyna commands", "dyna search", "gh -R owner/repo", "/box/mcp", "github_read"} {
		if !strings.Contains(CoreAgent, want) {
			t.Fatalf("CoreAgent missing %q", want)
		}
	}
	for _, forbidden := range []string{"dyna web search", "search_web", "dyna goal done", "dyna context show preamble"} {
		if strings.Contains(CoreAgent, forbidden) {
			t.Fatalf("CoreAgent leaked forbidden text %q", forbidden)
		}
	}
}
