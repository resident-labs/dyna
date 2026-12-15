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
				Role:      Worker,
				Name:      "neon",
				ID:        "ses_1",
				Room:      "dyna",
				RoomID:    "room_1",
				Parent:    "root",
				CoreTools: true,
				Harness:   tc.harness,
			})
			for _, forbidden := range []string{"Boxes have no gh", "mcp__github__", "tool_search", "Use loaded tools while available"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("%s core prompt leaked legacy text %q", tc.name, forbidden)
				}
			}
			for _, want := range []string{"dyna --help", "gh -R owner/repo", "/box/mcp/search", tc.wantReply} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s core prompt missing %q", tc.name, want)
				}
			}
		})
	}
}
