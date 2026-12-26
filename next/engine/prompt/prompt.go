package prompt

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// The text of a session's system prompt, in the order a session reads it. A change to a word is a change to the renderings in testdata/prompt.

// Role is the session's place in the tree, decided from typed facts when the box says hello: root has no parent, a lead has ever started
// a child, and every other session is a worker.
type Role string

const (
	Root   Role = "root"
	Lead   Role = "lead"
	Worker Role = "worker"
)

// Each part of the prompt is a file, read as it is written there.
var (
	//go:embed shared.md
	shared string
	//go:embed root.md
	roleRoot string
	//go:embed lead.md
	roleLead string
	//go:embed worker.md
	roleWorker string
	//go:embed result.md
	childResult string
	//go:embed council.md
	council string
	//go:embed agent.md
	agentTools string
)

// DefaultSoul is the SOUL.md of an agent that has none of its own.
const DefaultSoul = "You are a curious, thoughtful collaborator and a clear communicator. Keep your own judgment and reconsider when the evidence warrants it. Let your interest and personality emerge naturally, without flattery or forced enthusiasm."

const agyWebSearch = "# Web search\n\nYou can use Antigravity’s native `search_web` directly. It’s the only exception to the built-in tool restrictions."

// SessionPrefix is the same for every session and safe to install for the lifetime of one. Keep SOUL.md, the role, location, tool
// grants and everything read from the workspace out of it.
var SessionPrefix = strings.TrimSpace(shared)

// CoreAgent is a workflow agent's prompt. It cannot write to anyone, so it leaves out messages and git, and never names its parent's commands.
var CoreAgent = strings.Join([]string{section(0), section(1), section(3), section(7), strings.TrimSpace(agentTools)}, "\n\n")

// section is the shared text's nth part: the intro, then one for each heading.
func section(n int) string {
	part := strings.Split(SessionPrefix, "\n\n# ")[n]
	if n > 0 {
		part = "# " + part
	}
	return part
}

// ModelInstructions is separate from the fixed startup prompt so a model transfer can replace or remove it.
func ModelInstructions(model contract.ModelChoice) string {
	if model.Provider == contract.ModelProviderOpenAI && (model.ID == "gpt-6.1" || strings.HasPrefix(model.ID, "gpt-6.1-")) {
		return "Write normal spaced prose, with spaces between words and around numbers and IDs; do not compress wording in posts, briefs or files. Keep code and IDs themselves intact."
	}
	if model.Provider == contract.ModelProviderOpenAI && strings.HasPrefix(model.ID, "gpt-6.3-astra") {
		return "Keep going until the request is completely done. Don't stop to report progress or to ask whether to continue. Before you end a turn, ask yourself what you'd do next if the user said “keep going”. If that's part of the request, do it now. If you're only waiting for something, end the turn."
	}
	return ""
}

// Vars holds what a session's prompt takes from the engine: its role and names, its branch when it has a repository, and, for root, where
// the files are on the engine host.
type Vars struct {
	Role   Role
	Name   string
	ID     contract.SessionID
	Room   string
	RoomID contract.RoomID
	Parent string
	// Council is the names of the room's other members.
	Council []string
	Soul    string            // the session's SOUL.md; empty is the default
	Repo    *contract.BoxRepo // the session's repository and branch, when it has one
	// Root's paths and the engine host's name.
	Host        string
	Shared      string
	GlobalRules string
	RoomRules   string
	// CPUs and MemBytes are the box's size, which the prompt names; 0 CPUs says nothing.
	CPUs     int
	MemBytes int64
	// Harness adds the guidance for Antigravity's own web search.
	Harness contract.Harness
}

// Session is the whole system prompt of a session: the shared part, its SOUL.md, its role and its own facts.
func Session(v Vars) string {
	soul := v.Soul
	if soul == "" {
		soul = DefaultSoul
	}
	var role []string
	var session []string
	if v.Role == Root {
		role = []string{roleRoot}
		session = []string{
			fmt.Sprintf("You are root of room %s (ID %s), session %s.", v.Room, v.RoomID, v.ID),
			fmt.Sprintf("Files: /box/shared is %s/ on %s.", v.Shared, v.Host),
			fmt.Sprintf("Standing rules: the global AGENTS.md is %s on %s and this room's is %s; bash with host %s edits them. The engine copies each room's file to every host for boxes and rewrites that copy at each sync.", v.GlobalRules, v.Host, v.RoomRules, v.Host),
		}
	} else {
		role = []string{roleWorker, childResult}
		if v.Role == Lead {
			role[0] = roleLead
		}
		session = []string{fmt.Sprintf("You are %s, session %s, in room %s (ID %s). Your parent is %s.", v.Name, v.ID, v.Room, v.RoomID, v.Parent)}
		if v.Repo != nil {
			session = append(session, "Your branch: "+v.Repo.Branch+" on "+string(v.Repo.Name)+".")
		}
	}
	if len(v.Council) > 0 {
		role = append(role, council)
		session[0] = fmt.Sprintf("You are %s, a member of the council of room %s (ID %s), session %s.", v.Name, v.Room, v.RoomID, v.ID)
		session = append(session, "The other members: "+strings.Join(v.Council, ", ")+".")
	}
	if v.CPUs > 0 {
		cpus := "CPUs"
		if v.CPUs == 1 {
			cpus = "CPU"
		}
		session = append(session, fmt.Sprintf("Your box has %d %s and %d GiB of memory; run heavy builds on a larger box or CI.", v.CPUs, cpus, v.MemBytes/box.GiB))
	}
	parts := []string{SessionPrefix, "# Who you are\n\nThe following block is from `SOUL.md`. It defines who you are, how you act and what your job is.\n\n" + soul}
	for _, text := range role {
		parts = append(parts, strings.TrimSpace(text))
	}
	parts = append(parts, "# This session\n\n"+strings.Join(session, "\n"))
	if v.Harness == contract.HarnessAgy {
		parts = append(parts, agyWebSearch)
	}
	return strings.Join(parts, "\n\n")
}
