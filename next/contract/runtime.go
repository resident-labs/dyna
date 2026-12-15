package contract

// RuntimeHelloPath is where a provider runtime worker reads its conversation's RuntimeHello, on the stream the engine host opened
// for that one conversation. The engine fixes the session and generation when it opens the stream; nothing the worker sends names them.
const RuntimeHelloPath = "/v1/runtime/hello"

// RuntimeMCPPath is where a runtime calls a room MCP server its RuntimeHello grants, as /v1/mcp/<server>/: streamable HTTP MCP,
// which the engine forwards to the server the session's compute runs.
const RuntimeMCPPath = "/v1/mcp/"

// MaxModelRequestBytes limits both engine admission and worker buffering.
const MaxModelRequestBytes = 32 << 20

// ModelDeliveryHeader negotiates an acknowledgment on the private worker
// link. Neither this header nor the acknowledgment reaches a provider.
const ModelDeliveryHeader = "X-Dyna-Model-Delivery"

// ModelNotAdmittedHeader on a 503 is the engine's receipt that the model
// request never entered the proxy. Only a draining engine can issue it.
const ModelNotAdmittedHeader = "X-Dyna-Model-Not-Admitted"

// TurnHeader pins a runtime's model, tool or GitHub tool call to the turn it serves. The engine refuses the call unless that turn is
// the session's active turn on the stream's conversation generation.
const TurnHeader = "X-Dyna-Turn"

// HandoffHeader pins a runtime's model call to the HandoffAsk request it summarizes for, outside any turn. The engine refuses it
// unless that request is still outstanding on the stream's generation.
const HandoffHeader = "X-Dyna-Handoff"

// RuntimeHello describes one conversation to the provider runtime worker that serves it. It is fixed for the generation: a turn that
// names another model or harness belongs to a new conversation, never to this one.
type RuntimeHello struct {
	Session    SessionID   `json:"session"`
	Generation string      `json:"generation"`
	Harness    Harness     `json:"harness"`
	Model      ModelChoice `json:"model"`
	// Instructions and ModelInstructions are the same prompt parts a box hello gives.
	// SessionPrefix is the trusted, session-invariant start of Instructions.
	// An adapter with native system instructions can install it at setup.
	SessionPrefix     string          `json:"sessionPrefix,omitempty"`
	Instructions      string          `json:"instructions"`
	ModelInstructions string          `json:"modelInstructions,omitempty"`
	TextOnlyModels    []TextOnlyModel `json:"textOnlyModels,omitempty"`
	CompactTokens     int             `json:"compactTokens,omitempty"`
	Root              bool            `json:"root,omitempty"`
	GitHub            bool            `json:"github,omitempty"`
	Discord           bool            `json:"discord,omitempty"`
	// Workdir is the compute checkout's path, for the prompt alone: the runtime has no workspace and never opens it.
	Workdir string `json:"workdir,omitempty"`
	// MCP names the room servers granted to this conversation. Compute runs them;
	// the worker receives no command, credentials or upstream server address.
	MCP []string `json:"mcp,omitempty"`
	// SearchWeb opts an ordinary agy session into its approved native search.
	// It is never a grant for a workflow or another harness.
	SearchWeb bool `json:"searchWeb,omitempty"`
	// Agent says the conversation is an in-box agent's, rather than the session's own.
	Agent bool `json:"agent,omitempty"`
}
