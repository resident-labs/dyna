package contract

// GoalTextLimit is the most characters a goal and its done condition may have. An agent starts with them, and its goal is
// its line in the app.
const GoalTextLimit = 300

type GoalState string

const (
	GoalActive  GoalState = "active"
	GoalDone    GoalState = "done"
	GoalDropped GoalState = "dropped"
)

type GoalItemState string

const (
	GoalItemOpen    GoalItemState = "open"
	GoalItemDone    GoalItemState = "done"
	GoalItemDropped GoalItemState = "dropped"
)

// The events below are how a goal's life was recorded when agents kept goals. A task still starts and ends with them.

// GoalSet records a new goal, an edit or a new holder. It wakes a holder that someone else handed the goal to.
type GoalSet struct {
	Goal     GoalID    `json:"goal"`
	Session  SessionID `json:"session,omitempty"`
	Text     string    `json:"text"`
	DoneWhen string    `json:"doneWhen,omitempty"`
}

type GoalItemChanged struct {
	Goal   GoalID        `json:"goal"`
	Item   int           `json:"item"`
	Parent int           `json:"parent,omitempty"`
	Text   string        `json:"text"`
	State  GoalItemState `json:"state"`
}

type GoalEnded struct {
	Goal          GoalID    `json:"goal"`
	Session       SessionID `json:"session,omitempty"`
	State         GoalState `json:"state"`
	Summary       string    `json:"summary"`
	CompletedTurn TurnID    `json:"completedTurn,omitempty"`
}

func (GoalSet) EventType() EventType         { return "goal.set" }
func (GoalSet) isEventBody()                 {}
func (GoalItemChanged) EventType() EventType { return "goal.item_changed" }
func (GoalItemChanged) isEventBody()         {}
func (GoalEnded) EventType() EventType       { return "goal.ended" }
func (GoalEnded) isEventBody()               {}

type CheckinState string

const (
	CheckinIdle    CheckinState = "idle"
	CheckinStopped CheckinState = "stopped"
	CheckinBlocked CheckinState = "blocked"
)

// CheckinChild is one session a check-in reports: it holds an open goal and nothing is moving it.
type CheckinChild struct {
	Session SessionID    `json:"session"`
	Name    string       `json:"name"`
	Parent  string       `json:"parent,omitempty"` // its parent's name, when the report went past that parent
	State   CheckinState `json:"state"`
	Reason  string       `json:"reason,omitempty"`
	Idle    DurationMS   `json:"idle"`
	Silent  bool         `json:"silent,omitempty"` // its last turn ended with no reply to anyone
	Asking  bool         `json:"asking,omitempty"` // it has an open question for the owner
	Goal    GoalID       `json:"goal"`
	Text    string       `json:"text"`
	Open    int          `json:"open"` // the goal's open items
}

// CheckinDue is a report of sessions that hold open goals with nothing moving them. It is an engine notice: it wakes Session and owes no reply.
type CheckinDue struct {
	Session  SessionID      `json:"session"`
	Children []CheckinChild `json:"children"`
}

func (CheckinDue) EventType() EventType { return "checkin.due" }
func (CheckinDue) isEventBody()         {}

// SessionFailure is one session whose turn failed or whose box is failed or lost.
type SessionFailure struct {
	Session SessionID    `json:"session"`
	Name    string       `json:"name"`
	Parent  string       `json:"parent,omitempty"` // its parent's name, when the notice went past that parent
	Box     BoxState     `json:"box,omitempty"`    // failed or lost; empty for a failed turn
	BoxID   BoxID        `json:"boxId,omitempty"`
	Host    HostName     `json:"host,omitempty"`
	Cause   FailureCause `json:"cause,omitempty"`
	Reason  string       `json:"reason,omitempty"`
}

// SessionFailed is a failed turn, failed box or lasting loss of contact, reported by the engine. It wakes To and owes no reply.
type SessionFailed struct {
	To       SessionID        `json:"to"`
	Failures []SessionFailure `json:"failures"`
}

func (SessionFailed) EventType() EventType { return "session.failed" }
func (SessionFailed) isEventBody()         {}
