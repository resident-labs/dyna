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
			for _, want := range []string{
				"dyna --help",
				"dyna commands QUERY",
				"dyna search to search Dyna posts, sessions and rooms",
				"/box/mcp/dyna/tools/web_search",
				"gh -R owner/repo",
				"/box/mcp/search",
				tc.wantReply,
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s core prompt missing %q", tc.name, want)
				}
			}
		})
	}
}

func TestCoreAgentGuidesFilesystemWebSearchAndCommands(t *testing.T) {
	for _, want := range []string{
		"/box/mcp/dyna/tools/web_search",
		"dyna commands QUERY",
		"dyna search searches Dyna posts, sessions and rooms",
		"gh -R owner/repo",
		"/box/mcp",
		"github_read",
	} {
		if !strings.Contains(CoreAgent, want) {
			t.Fatalf("CoreAgent missing %q", want)
		}
	}
	for _, forbidden := range []string{"dyna web search", "dyna goal done", "dyna context show preamble", "dyna pr"} {
		if strings.Contains(CoreAgent, forbidden) {
			t.Fatalf("CoreAgent leaked forbidden text %q", forbidden)
		}
	}
}
