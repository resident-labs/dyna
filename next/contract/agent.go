package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

const (
	MethodAgentDispatch Method = "agent.dispatch"
	MethodAgentControl  Method = "agent.control"
	MethodAgentStarted  Method = "agent.started"
	MethodAgentEnded    Method = "agent.ended"
	MethodAgentPost     Method = "agent.post"
)

// AgentID names one turn of an in-box agent. A tool call that starts one uses its own call ID, so the transcript row of that call finds its agent.
type AgentID string

// AgentReadOnlyTools is the advisor's tool list, and a read-only workflow agent's: it reads files and changes nothing.
var AgentReadOnlyTools = []string{"read", "grep", "find", "ls"}

// AgentTools is a workflow agent's tool list: it reads and writes anywhere in the box and runs commands, as the session would.
var AgentTools = []string{"read", "write", "edit", "bash", "grep", "find", "ls"}

// AgentTurn asks a session's box to run one turn of an in-box agent: an agent with a conversation, a model and a tool list but no
// identity, so anything it could do it would do as the session whose box it runs in. The tool list is therefore its whole authority.
// The box runs it beside the session's own turn, and one turn per Name at a time: a second waits. It answers with agent.started and
// agent.ended. The advisor is one with an empty Run; a workflow agent belongs to a Run and Node.
type AgentTurn struct {
	Conversation *ConversationStart `json:"conversation,omitempty"`
	ID           AgentID            `json:"id"`
	Name         string             `json:"name"`
	Profile      WorkflowProfile    `json:"profile"`
	Tools        []string           `json:"tools"` // PiG built-ins, from AgentTools
	Instructions string             `json:"instructions"`
	// Dir is the agent's working directory: a worktree the box made for it, or another folder. Empty is the box's working tree.
	Dir string `json:"dir,omitempty"`
	// Schema is a JSON Schema the agent's result must match. It adds the StructuredOutput tool, and the box gives the agent up to
	// three turns to return a result that validates, which comes back in AgentEndedRequest.Result.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Post adds the post tool, which reaches the session whose box this is through agent.post.
	Post bool `json:"post,omitempty"`
	// Run and Node name the workflow run and node the agent works for. A workflow agent takes one of the box's agent slots and has
	// no cap on its tool calls; the advisor, with neither, takes no slot and has the cap.
	Run  WorkflowRunID `json:"run,omitempty"`
	Node string        `json:"node,omitempty"`
	// Persist keeps the conversation between turns of the name, in the box and in the engine's transcript copy. Without it each turn is new.
	Persist bool   `json:"persist,omitempty"`
	Prompt  string `json:"prompt"`
	// FreshPrompt is what a conversation that begins with this turn reads instead of Prompt, which assumes the earlier turns. Empty keeps Prompt.
	FreshPrompt string `json:"freshPrompt,omitempty"`
	// Orient puts the state of the parent's working repository ahead of the prompt.
	Orient bool `json:"orient,omitempty"`
	// TimeoutMS is how long after it receives the turn the box ends it itself, whether or not the engine is still there to stop it. A
	// duration, not a time, so a box clock that differs from the engine's changes nothing. Zero sets none.
	TimeoutMS int64 `json:"timeoutMs,omitempty"`
	// Turn and Delivery are the parent's running turn and one of its deliveries, which file the agent's transcript under that turn.
	Turn     TurnID      `json:"turn"`
	Delivery DeliverySeq `json:"delivery"`
}

// Key is what keys an agent's turn queue, conversation and folders: the advisor's name as it is, and for a workflow agent
// a hash of its run and name, so runs never share a name, none shares the advisor's, and any name makes a safe folder name.
func (turn AgentTurn) Key() string {
	if turn.Run == "" {
		return turn.Name
	}
	if !turn.Persist {
		sum := sha256.Sum256([]byte(turn.ID))
		return "once-" + hex.EncodeToString(sum[:8])
	}
	sum := sha256.Sum256([]byte(string(turn.Run) + "\x00" + turn.Name))
	return "wf-" + hex.EncodeToString(sum[:8])
}

// AgentDispatchRequest is made after the turn holds its name and slots. The
// engine checks the assignment and chooses the conversation, never the caller.
type AgentDispatchRequest struct {
	Workspace string    `json:"workspace"`
	Turn      AgentTurn `json:"turn"`
}

// Result is present when the engine ran the turn on a provider worker. In
// that case agent.ended has already been recorded; compute must not run it.
type AgentDispatchResponse struct {
	Result       *AgentEndedRequest `json:"result,omitempty"`
	Conversation ConversationStart  `json:"conversation"`
	Profile      WorkflowProfile    `json:"profile"`
}

// AgentReady tells compute to forward pending and subsequent controls. Until
// then it cannot know if this is a local or a provider-backed agent.
type AgentReady struct {
	ID AgentID `json:"id"`
}

func (AgentReady) BoxMessageType() BoxMessageType { return "agent.ready" }
func (AgentReady) isBoxMessageBody()              {}

// AgentControlRequest steers or stops one dispatched provider turn.
type AgentControlRequest struct {
	ID   AgentID `json:"id"`
	Text string  `json:"text,omitempty"`
	Stop bool    `json:"stop,omitempty"`
}
type AgentControlResponse struct{}

// AgentStop ends the agent's running turn. It answers with agent.ended and the text it had.
type AgentStop struct {
	ID AgentID `json:"id"`
}

// AgentStartedRequest says where the agent's turn begins in its session file, which the engine reads its steps from. Offset is
// the file's size before the turn's first record.
type AgentStartedRequest struct {
	ID         AgentID `json:"id"`
	Transcript string  `json:"transcript"`
	Offset     int64   `json:"offset"`
}
type AgentStartedResponse struct{}

// AgentEndedRequest is the agent's answer. Final is the turn's last text, or the text it had when it stopped. Fresh says the
// conversation began with this turn, whether it is new or the box lost the old one.
type AgentEndedRequest struct {
	Abandoned bool        `json:"abandoned,omitempty"` // the native session did not settle; never resume it
	ID        AgentID     `json:"id"`
	Final     string      `json:"final,omitempty"`
	Outcome   TurnOutcome `json:"outcome"`
	Error     string      `json:"error,omitempty"`
	Usage     Usage       `json:"usage"`
	Fresh     bool        `json:"fresh,omitempty"`
	// Result is the validated result of a turn with a Schema; RawText is the agent's latest text, for a result that failed.
	Result    json.RawMessage `json:"result,omitempty"`
	RawText   string          `json:"rawText,omitempty"`
	ToolCalls int             `json:"toolCalls,omitempty"`
}
type AgentEndedResponse struct{}

// AgentPostRequest is a post from an in-box agent to the session whose box it runs in, which reads it as an input. Attachments
// are files the box uploaded from the paths the agent gave.
type AgentPostRequest struct {
	ID          AgentID      `json:"id"`
	Text        string       `json:"text"`
	Data        JSONData     `json:"data,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
}
type AgentPostResponse struct{}

func (AgentTurn) BoxMessageType() BoxMessageType { return "agent.turn" }
func (AgentTurn) isBoxMessageBody()              {}
func (AgentStop) BoxMessageType() BoxMessageType { return "agent.stop" }
func (AgentStop) isBoxMessageBody()              {}
