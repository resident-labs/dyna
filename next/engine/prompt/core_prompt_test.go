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
	for _, forbidden := range []string{"dyna web search", "search_web", "dyna goal done", "dyna context show preamble", "--mention"} {
		if strings.Contains(CoreAgent, forbidden) {
			t.Fatalf("CoreAgent leaked forbidden text %q", forbidden)
		}
	}
}

func TestSessionPromptsDocumentPostMentionFlagForAllRolesAndHarnesses(t *testing.T) {
	for _, role := range []Role{Root, Lead, Worker} {
		for _, harness := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
			text := Session(Vars{
				Role:    role,
				Name:    string(role),
				ID:      "ses_1",
				Room:    "dyna",
				RoomID:  "room_1",
				Parent:  "root",
				Harness: harness,
			})
			for _, want := range []string{
				"dyna post --mention NAME ...",
				"@name in text only links the name and does not notify a session",
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("role=%s harness=%s missing %q", role, harness, want)
				}
			}
			if role == Root && !strings.Contains(text, "Posts without `--mention` in your room go to the owner.") {
				t.Fatalf("root harness=%s missing default owner routing note", harness)
			}
		}
	}
}

func TestTeammatePrinciplesAppearInCoreAgentAndAllSessions(t *testing.T) {
	principles := []string{
		"# Working with teammates",
		"**Share your approach early.**",
		"**Build big and fast, on one branch.**",
		"**Steer while it's being built.**",
		"**Validate once, when it's all written.**",
		"**Check a teammate's claim a different way.**",
		"**Don't agree blindly.**",
	}
	check := func(t *testing.T, label, text string) {
		t.Helper()
		userIdx := strings.Index(text, "# Working with the user")
		teammatesIdx := strings.Index(text, "# Working with teammates")
		taskIdx := strings.Index(text, "# Completing the task")
		if userIdx < 0 || teammatesIdx <= userIdx || taskIdx <= teammatesIdx {
			t.Fatalf("%s: expected # Working with teammates between # Working with the user and # Completing the task (got %d, %d, %d)", label, userIdx, teammatesIdx, taskIdx)
		}
		for _, want := range principles {
			if !strings.Contains(text, want) {
				t.Fatalf("%s missing %q", label, want)
			}
		}
	}

	check(t, "CoreAgent", CoreAgent)
	for _, role := range []Role{Root, Lead, Worker} {
		for _, harness := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
			text := Session(Vars{
				Role:    role,
				Name:    string(role),
				ID:      "ses_1",
				Room:    "dyna",
				RoomID:  "room_1",
				Parent:  "root",
				Harness: harness,
			})
			check(t, string(role)+"/"+string(harness), text)
		}
	}
}
