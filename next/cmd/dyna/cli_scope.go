package main

import (
	"os"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/spf13/cobra"
)

type cliScope string

const (
	scopeOwner cliScope = "owner"
	scopeBox   cliScope = "box"
	scopeAgent cliScope = "agent"
)

const cliScopeEnv = "DYNA_CLI_SCOPE"

// detectCLIScope picks the help visibility scope for this CLI invocation.
// Real authorization is always enforced on the engine/agent socket; this only hides commands the caller cannot use.
func detectCLIScope(socket string) cliScope {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(cliScopeEnv))) {
	case string(scopeOwner):
		return scopeOwner
	case string(scopeBox):
		return scopeBox
	case string(scopeAgent):
		return scopeAgent
	}
	const boxSocket = "/run/dyna/engine/engine.sock"
	if socket == boxSocket {
		return scopeBox
	}
	if _, err := os.Stat(boxSocket); err == nil && !strings.HasSuffix(socket, "/owner.sock") {
		return scopeBox
	}
	return scopeOwner
}

// applyHelpScope hides commands and owner-only flags that are outside scope's callable surface.
func applyHelpScope(root *cobra.Command, scope cliScope) {
	if scope == scopeOwner {
		return
	}
	allowed := map[*cobra.Command]bool{}
	keep := func(words []string) {
		cmd, rest, err := root.Find(words)
		if err != nil || len(rest) != 0 || cmd == root {
			return
		}
		for cur := cmd; cur != nil && cur != root; cur = cur.Parent() {
			allowed[cur] = true
		}
	}
	keep([]string{"version"})
	switch scope {
	case scopeBox:
		for _, a := range tools.AgentActions() {
			for _, binding := range a.CLI {
				keep(strings.Fields(binding))
			}
		}
		for _, b := range tools.BoxActions() {
			for _, binding := range b.CLI {
				keep(strings.Fields(binding))
			}
		}
		keep([]string{"bash"})
	case scopeAgent:
		keep([]string{"post"})
		for _, row := range tools.Methods() {
			if row.Access != tools.UserAccess || row.Scope != contract.ScopeRead {
				continue
			}
			for _, a := range row.Actions {
				for _, binding := range a.CLI {
					keep(strings.Fields(binding))
				}
			}
		}
	}
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, child := range cmd.Commands() {
			if !allowed[child] {
				child.Hidden = true
				continue
			}
			walk(child)
		}
	}
	walk(root)
	// Hide owner-only flags in box and workflow-agent help.
	for _, spec := range []struct {
		path  []string
		flags []string
	}{
		{[]string{"pr", "track"}, []string{"room", "session"}},
		{[]string{"issue", "track"}, []string{"room", "session"}},
		{[]string{"hostexec", "grant"}, []string{"room", "to"}},
	} {
		cmd, rest, err := root.Find(spec.path)
		if err == nil && len(rest) == 0 && cmd != root {
			for _, flag := range spec.flags {
				_ = cmd.Flags().MarkHidden(flag)
			}
		}
	}
}
