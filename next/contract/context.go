package contract

const (
	MethodContextSnapshot Method = "context.snapshot"
	MethodContextPrompt   Method = "context.prompt"
)

// ContextPromptRequest recovers one prompt section for the main session. Its bash socket supplies Turn and Workspace.
type ContextPromptRequest struct {
	Turn      TurnID            `json:"turn"`
	Workspace string            `json:"workspace"`
	Section   ContextSectionKey `json:"section"`
}

type ContextPromptResponse = ContextSnapshotResponse

// SessionRecovery is shared by the session preamble and the eager AGY bash tool.
// It contains no role-specific details or grants.
const SessionRecovery = "Dyna restores your role, AGENTS.md and skills on the next user message after a summary; if you need them mid-turn right after a summary, run `dyna context show preamble` or `dyna context show skills` and use read on the listed SKILL.md path."

type ContextSectionKey string

const (
	ContextPreamble  ContextSectionKey = "preamble"
	ContextTodos     ContextSectionKey = "dyna_todos"
	ContextChildren  ContextSectionKey = "dyna_children"
	ContextContacts  ContextSectionKey = "dyna_contacts"
	ContextRequests  ContextSectionKey = "dyna_requests"
	ContextHolds     ContextSectionKey = "dyna_holds"
	ContextProfiles  ContextSectionKey = "dyna_profiles"
	ContextUsage     ContextSectionKey = "dyna_usage"
	ContextRoom      ContextSectionKey = "dyna_room"
	ContextDiscord   ContextSectionKey = "dyna_discord"
	ContextWorkflows ContextSectionKey = "dyna_workflows"
	// The compute checkout's sections, named as PiG names its own so that they take their place.
	ContextProject      ContextSectionKey = "project_context"
	ContextSkills       ContextSectionKey = "skills"
	ContextLoadedSkills ContextSectionKey = "loaded_skills"
	ContextRoomTools    ContextSectionKey = "room_tools" // the room's own tools in /box/mcp/tools
	ContextCwd          ContextSectionKey = "cwd"
)

// ContextSnapshotRequest selects one section. An empty section requests all live sections, never prompt recovery.
type ContextSnapshotRequest struct {
	Section ContextSectionKey `json:"section,omitempty"`
}
type ContextSnapshotResponse struct {
	Sections []ContextSection `json:"sections"`
}
type ContextSection struct {
	Key  ContextSectionKey `json:"key"`
	Text string            `json:"text"`
}
