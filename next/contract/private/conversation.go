package private

import (
	"path/filepath"

	"github.com/resident-labs/dyna/contract"
)

// TranscriptDir scopes a runtime's files and acknowledgements to one generation.
func TranscriptDir(agent, generation string) string {
	if agent != "" {
		return filepath.Join("agents", agent, generation)
	}
	return filepath.Join("conversations", generation)
}

// Conversation binds the stream the engine host opened to a provider runtime for one conversation. The engine fixes every field
// when it opens the stream, from the session's current conversation; nothing the runtime sends names a session, room, generation
// or compute placement. It never crosses to compute or the runtime.
type Conversation struct {
	Session    contract.SessionID
	Room       contract.RoomID
	Generation string // the engine's conversation generation, never a provider's native session ID
	Workspace  string // the compute process the conversation's tool calls go to
	Activation Activation
	// Model is the effective model the conversation runs, fixed for its generation: a change of model hands off to a fresh
	// conversation.
	Model contract.ModelChoice
	// Codemode says a program started for this stream has exec: the profile has codemode on and the workspace can run it.
	Codemode bool
	// Agent is an in-box agent's opaque key, or empty for the session's own conversation.
	Agent string
}

// Pin is what one runtime request acts for. A zero Pin is the conversation alone.
type Pin struct {
	Turn     contract.TurnID      // the active turn on the conversation's generation
	Handoff  string               // an outstanding HandoffAsk request of the generation, for a model call outside any turn
	Delivery contract.DeliverySeq // with Turn: an input that turn took
	// Output is the turn a turn.output ends: the active turn on the generation, or one that already ended on it, so a runtime that
	// lost the answer can send the same output again. It never admits a model, tool or compute call.
	Output contract.TurnID
	// Invocation, with Turn, is a Dyna tool invocation the engine runs itself, with no compute: only its claim sets it. It admits
	// the session's active turn on a failed or lost box as well as a ready one, never a model, tool or compute call.
	Invocation string
}
