package contract

import (
	"encoding/json"
	"time"
)

// Workflows v2 run a script in the box of the session that starts it, its owner, with the owner's in-box agents as workers.
// Its Go names keep the 2 until v1, which still holds the names without it, is deleted.

const (
	MethodWorkflow2Run    Method = "workflow.run"
	MethodWorkflow2Script Method = "workflow.script"
	MethodWorkflow2Apply  Method = "workflow.apply"
	MethodWorkflow2Send   Method = "workflow.send"
	MethodWorkflow2Steer  Method = "workflow.steer"
	MethodWorkflow2Stop   Method = "workflow.stop"
	MethodWorkflow2List   Method = "workflow.list"
	MethodWorkflow2Status Method = "workflow.status"
	MethodWorkflow2Node   Method = "workflow.node"

	MethodWorkflow2NodeStart  Method = "workflow.node_start"
	MethodWorkflow2NodeEnd    Method = "workflow.node_end"
	MethodWorkflow2Take       Method = "workflow.take"
	MethodWorkflow2ItemEnd    Method = "workflow.item_end"
	MethodWorkflow2Post       Method = "workflow.post"
	MethodWorkflow2StatusLine Method = "workflow.status_line"
	MethodWorkflow2Ended      Method = "workflow.ended"
)

// WorkflowItemID names one inbox item: "wi_<ulid>".
type WorkflowItemID string

// Workflow2State is where a run stands. A persistent run is idle while its inbox is empty and nothing runs.
type Workflow2State string

const (
	Workflow2Running Workflow2State = "running"
	Workflow2Idle    Workflow2State = "idle"
	Workflow2Done    Workflow2State = "done"
	Workflow2Failed  Workflow2State = "failed" // the script threw
	Workflow2Stopped Workflow2State = "stopped"
)

// Live says the run has not ended: its owner's box runs its script.
func (s Workflow2State) Live() bool { return s == Workflow2Running || s == Workflow2Idle }

type Workflow2NodeState string

const (
	Workflow2NodeQueued  Workflow2NodeState = "queued" // the box has no agent slot for it yet
	Workflow2NodeRunning Workflow2NodeState = "running"
	Workflow2NodeDone    Workflow2NodeState = "done"
	Workflow2NodeFailed  Workflow2NodeState = "failed"
	Workflow2NodeStopped Workflow2NodeState = "stopped"
)

type Workflow2NodeKind string

const (
	Workflow2Agent Workflow2NodeKind = "agent"
	Workflow2Exec  Workflow2NodeKind = "exec"
)

type Workflow2ItemState string

const (
	Workflow2ItemWaiting Workflow2ItemState = "waiting"
	Workflow2ItemTaken   Workflow2ItemState = "taken"
	Workflow2ItemDone    Workflow2ItemState = "done"
	Workflow2ItemFailed  Workflow2ItemState = "failed"
)

// Workflow2Run is a run's summary, for list, events and the strip. Session is its owner, whose box runs it and who is its
// agents' parent. The counts are of its nodes; Waiting counts its inbox items waiting or taken. Result is the script's
// return value as JSON text, or why it failed; only status includes it, never list.
type Workflow2Run struct {
	Run         WorkflowRunID  `json:"run"`
	Room        RoomID         `json:"room"`
	Session     SessionID      `json:"session"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Profiles    []ProfileName  `json:"profiles"`
	Inbox       bool           `json:"inbox,omitempty"`
	Version     int            `json:"version"`
	State       Workflow2State `json:"state"`
	Status      string         `json:"status,omitempty"`
	Queued      int            `json:"queued"`
	Running     int            `json:"running"`
	Done        int            `json:"done"`
	Failed      int            `json:"failed"`
	Waiting     int            `json:"waiting,omitempty"`
	Usage       Usage          `json:"usage"`
	Started     time.Time      `json:"started"`
	Ended       time.Time      `json:"ended,omitzero"`
	Result      string         `json:"result,omitempty"`
}

// Workflow2Node is one agent() or exec() call of a run, without its prompt and result (workflow2.node reads those). Key is
// its cache key, stable across restarts; Seq orders first starts, which is the graph's order. Agent names its agent's turn,
// for transcript.read {session, agent}.
type Workflow2Node struct {
	Run          WorkflowRunID      `json:"run"`
	Key          string             `json:"key"`
	Seq          int                `json:"seq"`
	Kind         Workflow2NodeKind  `json:"kind"`
	Label        string             `json:"label"`
	Phase        string             `json:"phase,omitempty"`
	Lane         string             `json:"lane,omitempty"`
	Item         WorkflowItemID     `json:"item,omitempty"`
	Name         string             `json:"name,omitempty"`
	Profile      ProfileName        `json:"profile,omitempty"`
	State        Workflow2NodeState `json:"state"`
	Reason       string             `json:"reason,omitempty"`
	Agent        AgentID            `json:"agent,omitempty"`
	Branch       string             `json:"branch,omitempty"`
	Commit       string             `json:"commit,omitempty"`
	ToolCalls    int                `json:"toolCalls"`
	LastActivity time.Time          `json:"lastActivity,omitzero"`
	Usage        Usage              `json:"usage"`
	Started      time.Time          `json:"started,omitzero"`
	Ended        time.Time          `json:"ended,omitzero"`
}

// Workflow2Item is one entry of an inbox. Name is the inbox: a persistent run's meta.name, per room. From is who sent it: a
// session, the owner, or the engine for a subscription's event, which Subscription names and Event carries. Run is the run that
// took it; Stage and Reason say where and why a failed item failed.
type Workflow2Item struct {
	ID           WorkflowItemID     `json:"id"`
	Name         string             `json:"name"`
	Key          string             `json:"key,omitempty"`
	From         Principal          `json:"from"`
	Subscription SubscriptionID     `json:"subscription,omitempty"`
	Text         string             `json:"text,omitempty"`
	Data         json.RawMessage    `json:"data,omitempty"`
	Event        *Event             `json:"event,omitempty"`
	State        Workflow2ItemState `json:"state"`
	Run          WorkflowRunID      `json:"run,omitempty"`
	Stage        string             `json:"stage,omitempty"`
	Reason       string             `json:"reason,omitempty"`
	Created      time.Time          `json:"created"`
	Ended        time.Time          `json:"ended,omitzero"`
}

// WorkflowVia says which run, and which of its nodes, an owner's input comes from: its result, a script's post(), an agent's
// post or a failed item. The engine posts it from the owner to itself, so it wakes the owner, and the thread shows it as "name ›
// label".
type WorkflowVia struct {
	Run   WorkflowRunID  `json:"run"`
	Name  string         `json:"name"`
	Node  string         `json:"node,omitempty"`
	Label string         `json:"label,omitempty"`
	Item  WorkflowItemID `json:"item,omitempty"`
}

// Workflow2RunRequest starts a run owned by the calling session, in its box. Args is JSON text. Continue names a run of the
// session to give this script as its next version, keeping its ID, node cache, graph and inbox: a live run runs it in place
// of the old one, an ended one opens again.
type Workflow2RunRequest struct {
	Script   string        `json:"script" desc:"The script's JavaScript, starting with export const meta = {...}."`
	Args     string        `json:"args,omitempty" desc:"JSON text the script reads as args."`
	Continue WorkflowRunID `json:"continue,omitempty" desc:"A run of yours (wf_…) to give this script as its next version."`
	ClientID string        `json:"clientId,omitempty" desc:"Retry key: the same key returns the first run."`
}
type Workflow2RunResponse struct {
	Run     WorkflowRunID `json:"run"`
	Version int           `json:"version"`
}

// Workflow2ScriptRequest reads the exact source on demand for the owner's editor.
type Workflow2ScriptRequest struct {
	Run WorkflowRunID `json:"run"`
}
type Workflow2ScriptResponse struct {
	Script  string         `json:"script"`
	Version int            `json:"version"`
	State   Workflow2State `json:"state"`
}

// Workflow2ApplyRequest edits a live run, or reopens an ended one when Restart is true.
// Version and Restart must still match the run when the edit lands.
type Workflow2ApplyRequest struct {
	Run     WorkflowRunID `json:"run"`
	Script  string        `json:"script"`
	Version int           `json:"version"`
	Restart bool          `json:"restart"`
}
type Workflow2ApplyResponse = Workflow2RunResponse

// Workflow2SendRequest adds an item to the inbox Name of a room. A session may omit the room for its own. Data is JSON text.
type Workflow2SendRequest struct {
	Room RoomID   `json:"room,omitempty"`
	Name string   `json:"name" desc:"The inbox: a persistent run's meta.name."`
	Text string   `json:"text"`
	Data JSONData `json:"data,omitempty" desc:"JSON text the item carries."`
	Key  string   `json:"key,omitempty" desc:"The item's key, such as a PR."`
}
type Workflow2SendResponse struct {
	Item WorkflowItemID `json:"item"`
}

// Workflow2SteerRequest sends text to the agents of a run: the one Node names (a node key, a label or a named agent's name),
// or every running agent when Node is empty. A named agent with no running turn reads it at the start of its next one.
type Workflow2SteerRequest struct {
	Run  WorkflowRunID `json:"run"`
	Node string        `json:"node,omitempty" desc:"A node's key (or its first 6 or more characters), its label, or a named agent's name."`
	Text string        `json:"text"`
}
type Workflow2SteerResponse struct{}

// Workflow2StopRequest stops a whole run, or one running node (key, label or named agent's name) whose call then throws in the script.
type Workflow2StopRequest struct {
	Run  WorkflowRunID `json:"run"`
	Node string        `json:"node,omitempty" desc:"A running node's key (or its first 6 or more characters), its label, or a named agent's name."`
}
type Workflow2StopResponse struct{}

// Workflow2ListRequest names a room, and optionally one owner session in it. A session may omit the room for its own.
type Workflow2ListRequest struct {
	Room    RoomID    `json:"room,omitempty"`
	Session SessionID `json:"session,omitempty" desc:"Only the runs this session owns."`
}

// Workflow2ListResponse lists live runs first, then ended ones, newest first within each.
type Workflow2ListResponse struct {
	Runs []Workflow2Run `json:"runs"`
}

// Workflow2StatusRequest reads one run with its nodes and its newest Items inbox items (30 when zero), or those older than Before.
type Workflow2StatusRequest struct {
	Run    WorkflowRunID  `json:"run"`
	Items  int            `json:"items,omitempty" desc:"How many recent inbox items: 30 by default, at most 200."`
	Before WorkflowItemID `json:"before,omitempty" desc:"Only items older than this item (wi_…)."`
}
type Workflow2StatusResponse struct {
	Run   Workflow2Run    `json:"run"`
	Nodes []Workflow2Node `json:"nodes"`
	Items []Workflow2Item `json:"items"`
}

// Workflow2NodeRequest reads what a node row leaves out.
type Workflow2NodeRequest struct {
	Run WorkflowRunID `json:"run"`
	Key string        `json:"key"`
}

// Workflow2NodeResponse is a node's prompt or command, its result as JSON text, and a failed agent's last assistant text.
type Workflow2NodeResponse struct {
	Detail  string `json:"detail,omitempty"`
	Result  string `json:"result,omitempty"`
	RawText string `json:"rawText,omitempty"`
}

// BoxWorkflow2 is a live run as its owner's box runs it. Every hello carries the session's live runs, so a new box starts
// their scripts again; a newer Version for a run the box runs replaces its script in place.
type BoxWorkflow2 struct {
	Run            WorkflowRunID     `json:"run"`
	Name           string            `json:"name"`
	Script         string            `json:"script"`
	Version        int               `json:"version"`
	Args           string            `json:"args,omitempty"`
	Inbox          bool              `json:"inbox,omitempty"`
	Profiles       []WorkflowProfile `json:"profiles"` // in meta's order: the first is the default
	TextOnlyModels []TextOnlyModel   `json:"textOnlyModels,omitempty"`
}

// Workflow2Start gives the owner's box a run to start, or a live run's next script version.
type Workflow2Start struct {
	Run BoxWorkflow2 `json:"run"`
}

// Workflow2Steer carries steering to a run's agents: the running node Node names, the named agent Name names (queued for its
// next turn when none runs), or every running agent when both are empty.
type Workflow2Steer struct {
	Run  WorkflowRunID `json:"run"`
	Node string        `json:"node,omitempty"`
	Name string        `json:"name,omitempty"`
	Text string        `json:"text"`
}

// Workflow2Stop stops a run's script and agents, or only the node Node names, whose call throws "stopped by By".
type Workflow2Stop struct {
	Run  WorkflowRunID `json:"run"`
	Node string        `json:"node,omitempty"`
	By   string        `json:"by,omitempty"`
}

// Workflow2Items nudges the box: items wait in the run's inbox.
type Workflow2Items struct {
	Run WorkflowRunID `json:"run"`
}

func (Workflow2Start) BoxMessageType() BoxMessageType { return "workflow.start" }
func (Workflow2Start) isBoxMessageBody()              {}
func (Workflow2Steer) BoxMessageType() BoxMessageType { return "workflow.steer" }
func (Workflow2Steer) isBoxMessageBody()              {}
func (Workflow2Stop) BoxMessageType() BoxMessageType  { return "workflow.stop" }
func (Workflow2Stop) isBoxMessageBody()               {}
func (Workflow2Items) BoxMessageType() BoxMessageType { return "workflow.items" }
func (Workflow2Items) isBoxMessageBody()              {}

// Workflow2AgentGrant is absent on boxes predating agent dispatch. An empty grant
// is different: it chooses a writer in the session's own checkout.
type Workflow2AgentGrant struct {
	Cwd      string `json:"cwd,omitempty"`
	Worktree bool   `json:"worktree,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Workflow2NodeStartRequest looks a node up and records its start. Detail is the prompt or command. Queued records a node the
// box has no agent slot for yet; the box asks again without it when the node starts.
type Workflow2NodeStartRequest struct {
	Grant   *Workflow2AgentGrant `json:"grant,omitempty"`
	Run     WorkflowRunID        `json:"run"`
	Key     string               `json:"key"`
	Kind    Workflow2NodeKind    `json:"kind"`
	Label   string               `json:"label"`
	Phase   string               `json:"phase,omitempty"`
	Lane    string               `json:"lane,omitempty"`
	Item    WorkflowItemID       `json:"item,omitempty"`
	Name    string               `json:"name,omitempty"`
	Profile ProfileName          `json:"profile,omitempty"`
	Detail  string               `json:"detail"`
	Queued  bool                 `json:"queued,omitempty"`
}

// Workflow2NodeStartResponse carries a done agent node's saved result. An empty State means run it now (or join the agent the
// box already runs for it). Agent is the AgentID an agent node's turn uses, which its agents row and transcript go by.
type Workflow2NodeStartResponse struct {
	State   Workflow2NodeState `json:"state,omitempty"`
	Result  string             `json:"result,omitempty"`
	Reason  string             `json:"reason,omitempty"`
	RawText string             `json:"rawText,omitempty"`
	Agent   AgentID            `json:"agent,omitempty"`
	// Restarted says the node was already running: an earlier attempt began and may have left changes, or died with the box.
	Restarted bool `json:"restarted,omitempty"`
	// Steers are what the parent sent, oldest first: for a restarted node, what it was sent while it ran before; for a named agent,
	// what its name was sent while none of its nodes ran.
	Steers []string `json:"steers,omitempty"`
}

// Workflow2NodeEndRequest records a node's outcome. Result is JSON text; RawText is a failed agent's last assistant text.
type Workflow2NodeEndRequest struct {
	Run       WorkflowRunID      `json:"run"`
	Key       string             `json:"key"`
	State     Workflow2NodeState `json:"state"`
	Result    string             `json:"result,omitempty"`
	Reason    string             `json:"reason,omitempty"`
	RawText   string             `json:"rawText,omitempty"`
	Usage     Usage              `json:"usage"`
	Branch    string             `json:"branch,omitempty"`
	Commit    string             `json:"commit,omitempty"`
	ToolCalls int                `json:"toolCalls,omitempty"`
}
type Workflow2NodeEndResponse struct{}

// Workflow2TakeRequest takes up to Max waiting items from the run's inbox, oldest first, and marks them taken. With Retake it
// returns instead the items the run took and never ended, oldest first: a script that starts again asks for those once.
type Workflow2TakeRequest struct {
	Run    WorkflowRunID `json:"run"`
	Max    int           `json:"max"`
	Retake bool          `json:"retake,omitempty"`
}
type Workflow2TakeResponse struct {
	Items []Workflow2Item `json:"items"`
}

// Workflow2ItemEndRequest ends a taken item. A failed item tells the owner which stage failed and why; the run goes on.
type Workflow2ItemEndRequest struct {
	Run    WorkflowRunID      `json:"run"`
	Item   WorkflowItemID     `json:"item"`
	State  Workflow2ItemState `json:"state"`
	Stage  string             `json:"stage,omitempty"`
	Reason string             `json:"reason,omitempty"`
}
type Workflow2ItemEndResponse struct{}

// Workflow2PostRequest is a script's post(): it reaches the owner as an input. Data is JSON text; Attachments are files the box
// uploaded first, as a session's post does. Key names the call within the run (as a node key does), so a script that starts
// again posts it once: a repeat of a run's key is accepted and changes nothing.
type Workflow2PostRequest struct {
	Run         WorkflowRunID `json:"run"`
	Key         string        `json:"key,omitempty"`
	Text        string        `json:"text"`
	Data        JSONData      `json:"data,omitempty"`
	Attachments []Attachment  `json:"attachments,omitempty"`
}
type Workflow2PostResponse struct{}

// Workflow2StatusLineRequest is a script's status() line; empty clears it.
type Workflow2StatusLineRequest struct {
	Run  WorkflowRunID `json:"run"`
	Text string        `json:"text"`
}
type Workflow2StatusLineResponse struct{}

// Workflow2EndedRequest ends a run: its script returned (done, Result its return value as JSON text) or threw (failed, with
// Reason). The owner hears of it as an input.
type Workflow2EndedRequest struct {
	Run WorkflowRunID `json:"run"`
	// Version is the script version that ended; the engine ignores an end from an older version than the run's, as when a continue
	// lands just as the script ends.
	Version int            `json:"version"`
	State   Workflow2State `json:"state"`
	Result  string         `json:"result,omitempty"`
	Reason  string         `json:"reason,omitempty"`
}
type Workflow2EndedResponse struct{}

// Workflow2Changed carries a run's summary when it starts, changes state, writes a status line or its counts change.
type Workflow2Changed struct {
	Run Workflow2Run `json:"run"`
}

// Workflow2NodeChanged carries a node row when it changes, for open graphs.
type Workflow2NodeChanged struct {
	Node Workflow2Node `json:"node"`
}

// Workflow2ItemChanged carries an inbox item when it changes.
type Workflow2ItemChanged struct {
	Item Workflow2Item `json:"item"`
}

func (Workflow2Changed) EventType() EventType     { return "workflow.changed" }
func (Workflow2Changed) isEventBody()             {}
func (Workflow2NodeChanged) EventType() EventType { return "workflow.node" }
func (Workflow2NodeChanged) isEventBody()         {}
func (Workflow2ItemChanged) EventType() EventType { return "workflow.item" }
func (Workflow2ItemChanged) isEventBody()         {}
