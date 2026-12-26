package contract

// WorkerHeader identifies an in-box agent so its model calls keep their own account affinity.
const WorkerHeader = "X-Dyna-Worker"

// WorkflowProfile is one profile of meta.profiles, as a worker needs it.
type WorkflowProfile struct {
	Name              ProfileName `json:"name"`
	Model             ModelChoice `json:"model"`
	Unavailable       bool        `json:"unavailable,omitempty"` // still declared in meta, but removed from the profile configuration
	CompactTokens     int         `json:"compactTokens,omitempty"`
	MaxConcurrent     int         `json:"maxConcurrent,omitempty"`
	ModelInstructions string      `json:"modelInstructions,omitempty"`
	// Codemode is set by the engine as it dispatches a turn: the profile has codemode on and the box can run exec for agents.
	// A provider worker from before it ignores the field, and its agent keeps bash.
	Codemode bool `json:"codemode,omitempty"`
}

// WorkflowState records the script's outcome, independent of any failures it handled.
type WorkflowState string

const (
	WorkflowRunning WorkflowState = "running"
	WorkflowDone    WorkflowState = "done"
	WorkflowFailed  WorkflowState = "failed" // the script threw
	WorkflowStopped WorkflowState = "stopped"
)

// WorkflowEnded is the room's record of a v1 run's outcome.
type WorkflowEnded struct {
	Run         WorkflowRunID `json:"run"`
	Session     SessionID     `json:"session"`
	Name        string        `json:"name"`
	State       WorkflowState `json:"state"`
	Steps       int           `json:"steps,omitempty"`
	Failed      int           `json:"failed"`
	FailedSteps []string      `json:"failedSteps,omitempty"`
	Usage       Usage         `json:"usage"`
}

func (WorkflowEnded) EventType() EventType { return "workflow.ended" }
func (WorkflowEnded) isEventBody()         {}
