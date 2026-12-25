package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPostHelpByScope(t *testing.T) {
	helpOf := func(scope cliScope) string {
		root := newRootCmdForScope(scope)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"post", "--help"})
		if err := root.Execute(); err != nil {
			t.Fatalf("scope %s: %v", scope, err)
		}
		return out.String()
	}

	box := helpOf(scopeBox)
	for _, want := range []string{`dyna post --mention reviewer`, `@name`, `A post in your room that names no session goes to the user.`} {
		if !strings.Contains(box, want) {
			t.Fatalf("box post help missing %q:\n%s", want, box)
		}
	}

	owner := helpOf(scopeOwner)
	for _, want := range []string{`dyna post --room myroom --mention reviewer`, `@name`, `--mention`} {
		if !strings.Contains(owner, want) {
			t.Fatalf("owner post help missing %q:\n%s", want, owner)
		}
	}

	agent := helpOf(scopeAgent)
	if !strings.Contains(agent, "parent session") {
		t.Fatalf("agent post help should stay parent-only:\n%s", agent)
	}
	for _, forbidden := range []string{"--mention", "@name", "reviewer", "notify"} {
		if strings.Contains(agent, forbidden) {
			t.Fatalf("agent post help leaked %q:\n%s", forbidden, agent)
		}
	}
}
