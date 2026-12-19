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

const ownerSocketHint = "dyna-owner-socket"

// Not every command omitted from the box tool bindings needs the owner socket.
func outsideOwnerCLI(path string) bool {
	switch strings.TrimPrefix(path, "dyna ") {
	case "box-agent", "agy-hook", "engine", "proxy", "provider", "mcpfs", "build-cache", "stage-binary", "stage-host-binaries", "runtime-upgrade", "ci-egress", "share", "web",
		"computer start", "computer stream", "host relocate-engine", "subscription events":
		return true
	case "workflow node", "op list": // UserAccess methods without CLI bindings
		return true
	}
	return false
}

func appendHelpNote(cmd *cobra.Command, note string) {
	if cmd.Long == "" {
		cmd.Long = cmd.Short
	}
	if cmd.Long != "" {
		cmd.Long += "\n\n"
	}
	cmd.Long += note
}

// Cobra still serves direct help for hidden commands and their descendants.
// Mark the same tree for commands search without changing its short descriptions.
func markOwnerCommand(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}
	cmd.Annotations[ownerSocketHint] = "true"
	appendHelpNote(cmd, "This command uses the owner socket and cannot run on the box socket. Room roots run it via the owner CLI on the engine host (see the dyna-admin skill).")
	for _, child := range cmd.Commands() {
		if !child.Hidden {
			markOwnerCommand(child)
		}
	}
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
	keep([]string{"commands"})
	switch scope {
	case scopeBox:
		if cmd, _, err := root.Find([]string{"context", "show"}); err == nil {
			cmd.Long = cmd.Short + " Use preamble for your current session instructions or skills for available skills and their paths."
		}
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
		keep([]string{"mcp", "invoke"})
		keep([]string{"mcp", "read"})
		keep([]string{"mcp", "show"})
		keep([]string{"mcp", "search"})
	case scopeAgent:
		keep([]string{"post"})
		keep([]string{"mcp", "invoke"})
		keep([]string{"mcp", "read"})
		keep([]string{"mcp", "show"})
		keep([]string{"mcp", "search"})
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
	// Hide web (owner login + hidden compatibility web search) in box and agent help:
	// /box/mcp/dyna/tools/web_search is the canonical web search tool for boxes and workflow agents.
	if cmd, rest, err := root.Find([]string{"web"}); err == nil && len(rest) == 0 && cmd != root {
		delete(allowed, cmd)
	}
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		hidOwnerChild := false
		for _, child := range cmd.Commands() {
			if !allowed[child] {
				if scope == scopeBox && !child.Hidden && !outsideOwnerCLI(child.CommandPath()) {
					markOwnerCommand(child)
					hidOwnerChild = true
				}
				child.Hidden = true
				continue
			}
			walk(child)
		}
		if hidOwnerChild {
			appendHelpNote(cmd, "Additional owner-only commands are hidden on the box socket. Room roots run them via the owner CLI on the engine host (see the dyna-admin skill).")
		}
	}
	walk(root)
	// Hide owner-only flags in box and workflow-agent help.
	// Note: hostexec grant --to is valid for managed descendants, so only --room is hidden there.
	hiddenFlags := []struct {
		path  []string
		flags []string
	}{
		{[]string{"pr", "track"}, []string{"room", "session"}},
		{[]string{"issue", "track"}, []string{"room", "session"}},
		{[]string{"hostexec", "grant"}, []string{"room"}},
		{[]string{"post"}, []string{"visual-reply"}},
	}
	if scope == scopeAgent {
		hiddenFlags = append(hiddenFlags, struct {
			path  []string
			flags []string
		}{[]string{"post"}, []string{"end-turn", "client-id", "mention", "home", "reply-to", "forward", "update", "room", "html", "allow-net"}})
	}
	for _, spec := range hiddenFlags {
		cmd, rest, err := root.Find(spec.path)
		if err == nil && len(rest) == 0 && cmd != root {
			for _, flag := range spec.flags {
				_ = cmd.Flags().MarkHidden(flag)
			}
		}
	}
	// Replace MCP-only parameter names in shared tool descriptions with CLI flag wording for box/agent help.
	postShort := "Post text, attach files (--attach) or publish a visual (--html; --update). Use --mention NAME to notify a session; --end-turn ends a PiG turn."
	if cmd, rest, err := root.Find([]string{"post"}); err == nil && len(rest) == 0 && cmd != root {
		if scope == scopeAgent {
			postShort = "Post text or attach files (--attach) to your parent session."
			cmd.Long = "Post text or attach files to your parent session. Pass TEXT as an argument, pass '-' to read stdin, or pipe stdin when TEXT is omitted."
			cmd.Example = `  dyna post "Need input before continuing"`
		} else {
			cmd.Long = "Post text, attach files or send a visual card. Pass TEXT as an argument, pass '-' to read stdin, or pipe stdin when TEXT is omitted. Pass --mention NAME to deliver to a session; writing @name in TEXT only links the name and does not notify a session. Without --mention, a post in your room goes to the owner."
			cmd.Example = `  dyna post --mention reviewer "Please review this branch"`
		}
	}
	for _, override := range []struct {
		path  []string
		short string
	}{
		{[]string{"post"}, postShort},
		{[]string{"session", "list"}, "List sessions in room (default: yours). Use --parent, --limit, --after, and --json for the full {sessions, next} cursor response."},
		{[]string{"transcript"}, "Read a session's turns in your own room (omit SESSION for your own). Use --turn, --item, --offset, --before and --limit."},
	} {
		cmd, rest, err := root.Find(override.path)
		if err == nil && len(rest) == 0 && cmd != root {
			cmd.Short = override.short
		}
	}
}
