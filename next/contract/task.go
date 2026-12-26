package contract

import "time"

const (
	MethodTaskStart  Method = "task.start"
	MethodTaskList   Method = "task.list"
	MethodTaskCancel Method = "task.cancel"
	MethodTaskResume Method = "task.resume"
	MethodTaskDone   Method = "task.done"
)

type TaskState string

const (
	TaskWaiting   TaskState = "waiting"
	TaskRunning   TaskState = "running"
	TaskSettling  TaskState = "settling"
	TaskSuspended TaskState = "suspended"
	TaskDone      TaskState = "done"
	TaskDropped   TaskState = "dropped"
	TaskCancelled TaskState = "cancelled"
	TaskExpired   TaskState = "expired"
	TaskBlocked   TaskState = "blocked"
)

// A task's dedicated lead identifies it even if the session name is reused.
// Each cycle has its own goal and deadline. Before the first tick, Started
// and Deadline are zero.
type Task struct {
	Lead     SessionID  `json:"lead"`
	Name     string     `json:"name"`
	Room     RoomID     `json:"room"`
	Ongoing  bool       `json:"ongoing,omitempty"`
	Every    Duration   `json:"every,omitempty"`
	Cycle    int64      `json:"cycle"`
	Next     *time.Time `json:"next,omitempty"`
	Goal     GoalID     `json:"goal"`
	Text     string     `json:"text"`
	DoneWhen string     `json:"doneWhen"`
	Started  time.Time  `json:"started"`
	Deadline time.Time  `json:"deadline"`
	Ended    *time.Time `json:"ended,omitempty"`
	State    TaskState  `json:"state"`
	Summary  string     `json:"summary,omitempty"`
}

// TaskStartRequest accepts session.start's placement and brief, but not a
// parent: the lead is always a new child of the room root.
type TaskStartRequest struct {
	ClientID string      `json:"clientId"`
	Room     RoomID      `json:"room,omitempty"`
	Name     string      `json:"-"` // see SessionStartRequest
	OldCLI   string      `json:"name,omitempty" desc:"Ignored. Dyna picks the name; a box that still runs an older CLI sends one."`
	Repo     RepoName    `json:"repo,omitempty"`
	Profile  ProfileName `json:"profile"`
	Goal     string      `json:"goal"`
	DoneWhen string      `json:"doneWhen"`
	Brief    string      `json:"brief,omitempty"`
	Size     BoxSizeName `json:"size,omitempty"`
	SameHost bool        `json:"sameHost,omitempty"`
	Host     HostName    `json:"host,omitempty"`
	GPU      GPUGiB      `json:"gpu,omitempty" desc:"GiB of GPU memory on one card."`
	Compose  string      `json:"compose,omitempty"`
	Duration Duration    `json:"duration,omitempty"`
	Ongoing  bool        `json:"ongoing,omitempty"`
	Every    Duration    `json:"every,omitempty"`
}

// SessionStart gives the lead's start parameters. The engine supplies the root.
func (r TaskStartRequest) SessionStart() SessionStartRequest {
	return SessionStartRequest{
		ClientID: r.ClientID, Room: r.Room, Name: r.Name, Repo: r.Repo, Profile: r.Profile,
		Goal: r.Goal, DoneWhen: r.DoneWhen, Brief: r.Brief, Size: r.Size,
		SameHost: r.SameHost, Host: r.Host, GPU: r.GPU, Compose: r.Compose,
	}
}

type TaskStartResponse struct {
	Task Task `json:"task"`
}

type TaskListRequest struct {
	Room RoomID `json:"room,omitempty"`
	All  bool   `json:"all,omitempty"`
}
type TaskListResponse struct {
	Tasks []Task `json:"tasks"`
}

type TaskCancelRequest struct {
	Room RoomID    `json:"room,omitempty"`
	Lead SessionID `json:"lead"`
}
type TaskCancelResponse struct{}

// TaskResumeRequest identifies the exact suspended cycle of an ongoing task.
type TaskResumeRequest struct {
	Room  RoomID    `json:"room,omitempty"`
	Lead  SessionID `json:"lead"`
	Cycle int64     `json:"cycle"`
}
type TaskResumeResponse struct {
	Task Task `json:"task"`
}

// TaskDoneRequest is how a task's lead ends its own task. Summary is the result for whoever started it.
type TaskDoneRequest struct {
	Summary string `json:"summary"`
}
type TaskDoneResponse struct {
	CompletedTurn TurnID `json:"completedTurn,omitempty"` // the calling turn, which ends with the task
}
