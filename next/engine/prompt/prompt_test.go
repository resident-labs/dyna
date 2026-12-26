package prompt

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

var roles = []Role{Root, Lead, Worker}

func TestEveryAgentStartsWithTheSharedPart(t *testing.T) {
	const own = "You look for what breaks."
	for _, role := range roles {
		for _, harness := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
			v := Vars{Role: role, Name: "Maeve", Host: "engine-host", RoomRules: "/private/room-rules", GlobalRules: "/private/global-rules", Harness: harness}
			text := Session(v)
			if !strings.HasPrefix(text, SessionPrefix+"\n\n# Who you are\n") || !strings.Contains(text, DefaultSoul+"\n\n# Your role") {
				t.Errorf("%s on %s: SOUL.md must stand between the shared part and the role", role, harness)
			}
			for _, detail := range []string{v.Host, v.RoomRules, v.GlobalRules} {
				if strings.Contains(SessionPrefix, detail) || strings.Contains(text, detail) != (role == Root) {
					t.Errorf("wrong scope for %s in %s", detail, role)
				}
			}
			if strings.Contains(text, "# Web search") != (harness == contract.HarnessAgy) {
				t.Errorf("%s: only Antigravity has a web search of its own", harness)
			}
			if strings.Contains(text, "The owner") || strings.Contains(text, "the owner") {
				t.Errorf("%s: the prompt says the user", role)
			}
			v.Soul = own
			if text := Session(v); !strings.Contains(text, own) || strings.Contains(text, DefaultSoul) {
				t.Errorf("%s: its own SOUL.md must replace the default", role)
			}
		}
	}
}

func TestAWorkflowAgentIsNotToldToWriteToAnyone(t *testing.T) {
	for _, want := range []string{"# How you write", "# Taking care", "# Working with teammates", "dyna web QUERY", "github_read"} {
		if !strings.Contains(CoreAgent, want) {
			t.Errorf("CoreAgent misses %q", want)
		}
	}
	for _, not := range []string{"@name", "# Git", "SOUL.md", "search_web"} {
		if strings.Contains(CoreAgent, not) {
			t.Errorf("CoreAgent has %q", not)
		}
	}
}

// With exec, a workflow agent's prompt names it in place of bash, and nothing else changes.
func TestAWorkflowAgentWithExecIsToldOfIt(t *testing.T) {
	text := contract.ExecAgentPrompt(CoreAgent)
	head, _, _ := strings.Cut(CoreAgent, "When you have bash")
	_, tail, _ := strings.Cut(CoreAgent, "\n\nExchange files with the room")
	if !strings.HasPrefix(text, head+"Your main tools are read, write, edit and exec.") || !strings.HasSuffix(text, "\n\nExchange files with the room"+tail) || strings.Contains(text, "When you have bash") {
		t.Fatal(text)
	}
}

func TestOnlyAstraIsToldToKeepGoing(t *testing.T) {
	for id, want := range map[string]bool{"gpt-6.3-astra": true, "gpt-6.1-sol": false, "gpt-6.3": false} {
		if got := strings.Contains(ModelInstructions(contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: id}), "Keep going"); got != want {
			t.Errorf("%s: %v", id, got)
		}
	}
}

func TestCodemodeNamesExecInPlaceOfBash(t *testing.T) {
	text := contract.ExecPrompt(Session(Vars{Role: Worker}))
	if !strings.Contains(text, "read, write, edit, todo and exec") || strings.Contains(text, "bash and job") || !strings.Contains(text, "`/box/scratch`") || !strings.HasPrefix(text, contract.ExecPrompt(SessionPrefix)) {
		t.Fatal(text)
	}
}
