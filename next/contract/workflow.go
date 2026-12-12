package contract

import "time"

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
}

// Workflows v1's event vocabulary remains readable. Only workflow.ended was stored;
// step, status and pause changes belonged to the old live stream.

// WorkflowState records the script's outcome, independent of any failures it handled.
type WorkflowState string

const (
	WorkflowRunning WorkflowState = "running"
	WorkflowDone    WorkflowState = "done"
	WorkflowFailed  WorkflowState = "failed" // the script threw
	WorkflowStopped WorkflowState = "stopped"
)

type WorkflowStepKind string

const (
	WorkflowStepAgent    WorkflowStepKind = "agent"
	WorkflowStepCommand  WorkflowStepKind = "run"
	WorkflowStepPost     WorkflowStepKind = "post"
	WorkflowStepWorkflow WorkflowStepKind = "workflow"
	WorkflowStepLog      WorkflowStepKind = "log"
)

type WorkflowStepState string

const (
	WorkflowStepRunning WorkflowStepState = "running"
	WorkflowStepDone    WorkflowStepState = "done"
	WorkflowStepFailed  WorkflowStepState = "failed"
)

// WorkflowStep is one journal row, without its result. Version is the script version that started it; a step a resumed run
// kept has none. Lane names the key the step is about, as the script tagged it, and Phase its stage.
type WorkflowStep struct {
	Key          string            `json:"key"`
	Parent       string            `json:"parent,omitempty"`
	Kind         WorkflowStepKind  `json:"kind"`
	Name         string            `json:"name"`
	Phase        string            `json:"phase,omitempty"`
	Lane         string            `json:"lane,omitempty"`
	Profile      ProfileName       `json:"profile,omitempty"`
	Version      int               `json:"version,omitempty"`
	State        WorkflowStepState `json:"state"`
	Reason       string            `json:"reason,omitempty"`
	Transcript   string            `json:"transcript,omitempty"` // the worker's session file, as transcript.append names it
	ToolCalls    int               `json:"toolCalls"`
	LastActivity time.Time         `json:"lastActivity,omitzero"`
	More         bool              `json:"more,omitempty"`
	Usage        Usage             `json:"usage"`
	Started      time.Time         `json:"started"`
	Ended        time.Time         `json:"ended,omitzero"`
}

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

// WorkflowStepChanged is a journal update from the v1 live stream.
type WorkflowStepChanged struct {
	Run     WorkflowRunID `json:"run"`
	Session SessionID     `json:"session"`
	Step    WorkflowStep  `json:"step"`
	Steps   int           `json:"steps"`
	Running int           `json:"running"`
	Failed  int           `json:"failed"`
}

func (WorkflowStepChanged) EventType() EventType { return "workflow.step_changed" }
func (WorkflowStepChanged) isEventBody()         {}

// WorkflowStatusChanged is a script status line from the v1 live stream.
type WorkflowStatusChanged struct {
	Run     WorkflowRunID `json:"run"`
	Session SessionID     `json:"session"`
	Status  string        `json:"status"`
}

func (WorkflowStatusChanged) EventType() EventType { return "workflow.status_changed" }
func (WorkflowStatusChanged) isEventBody()         {}

// WorkflowPauseChanged is a pause or unpause from the v1 live stream.
type WorkflowPauseChanged struct {
	Run     WorkflowRunID `json:"run"`
	Session SessionID     `json:"session"`
	Paused  bool          `json:"paused"`
	Step    string        `json:"step,omitempty"`
}

func (WorkflowPauseChanged) EventType() EventType { return "workflow.pause_changed" }
func (WorkflowPauseChanged) isEventBody()         {}
