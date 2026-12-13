package contract

const MethodContextSnapshot Method = "context.snapshot"

type ContextSectionKey string

const (
	ContextGoal      ContextSectionKey = "dyna_goal"
	ContextChildren  ContextSectionKey = "dyna_children"
	ContextContacts  ContextSectionKey = "dyna_contacts"
	ContextRequests  ContextSectionKey = "dyna_requests"
	ContextHolds     ContextSectionKey = "dyna_holds"
	ContextProfiles  ContextSectionKey = "dyna_profiles"
	ContextUsage     ContextSectionKey = "dyna_usage"
	ContextRoom      ContextSectionKey = "dyna_room"
	ContextDiscord   ContextSectionKey = "dyna_discord"
	ContextWorkflows ContextSectionKey = "dyna_workflows"
	ContextAdvisor   ContextSectionKey = "dyna_advisor"
	// The compute checkout's sections, named as PiG names its own so that they take their place.
	ContextProject ContextSectionKey = "project_context"
	ContextSkills  ContextSectionKey = "skills"
	ContextCwd     ContextSectionKey = "cwd"
)

// ContextSnapshotRequest selects one section. An empty section requests all sections.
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
