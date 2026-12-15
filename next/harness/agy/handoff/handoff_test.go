package handoff

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestPrompt(t *testing.T) {
	if got := Prompt("CTX", "hello"); got != "CTX\n\nUser message:\nhello" {
		t.Fatal(got)
	}
	if got := Prompt("CTX", "  "); got != "CTX\n\nUser message:\n"+Continue {
		t.Fatal(got)
	}
	if got := Prompt("", "hello"); got != "hello" {
		t.Fatal(got)
	}
}

// Carried text keeps paths and quotes the slash commands a summary may name, so agy runs none of them.
func TestCarriedQuotesSlashCommandsWithoutTouchingPaths(t *testing.T) {
	got := Carried(contract.ConversationStart{Recovery: "/compact and then /goal ship it", Summary: "checked /usr/bin/env and https://example.com/path and a / b\n/clear"})
	if want := "/\u2060compact and then /\u2060goal ship it\n\nchecked /usr/bin/env and https://example.com/path and a / b\n/\u2060clear"; got != want {
		t.Fatalf("got %q", got)
	}
	if got := Carried(contract.ConversationStart{Summary: "only a summary"}); got != "only a summary" {
		t.Fatalf("got %q", got)
	}
}

// The notice claims nothing the box cannot know: not that the workspace or its jobs survived.
func TestRecoveryAsksToCheckTheWorkspaceFirst(t *testing.T) {
	if strings.Contains(Recovery, "Same Dyna session and workspace") || !strings.Contains(Recovery, "may not have survived") || !strings.Contains(Recovery, "dyna transcript --limit 5") {
		t.Fatal(Recovery)
	}
}
