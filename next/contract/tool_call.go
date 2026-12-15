package contract

import (
	"context"
	"encoding/json"
	"strings"
)

// Side headers carry turn-completion opt-in, verified signals, tool-surface negotiation, and compute
// readiness across HTTP legs so older strict JSON decoders stay backwards-compatible across rollbacks.
const (
	CanEndTurnHeader    = "X-Dyna-Can-End-Turn"
	EndPostsHeader      = "X-Dyna-End-Posts"
	TaskCompletedHeader = "X-Dyna-Task-Completed"
	ToolModesHeader     = "X-Dyna-Tool-Modes"
	ToolModeHeader      = "X-Dyna-Tool-Mode"
	ComputeReadyHeader  = "X-Dyna-Compute-Ready"
)

// ToolMode identifies which model-facing tool surface a runtime worker opened with.
type ToolMode string

const (
	ToolModeLegacy ToolMode = "legacy"
	ToolModeCore   ToolMode = "core"
)

// CoreTools are the five workspace tools exposed by core-tools-only sessions.
var CoreTools = []string{"read", "write", "edit", "bash", "job"}

// SupportsCoreTools reports whether a worker's ToolModesHeader advertises core-tools-only support.
func SupportsCoreTools(raw string) bool {
	for part := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(part) == string(ToolModeCore) {
			return true
		}
	}
	return false
}

// SupportsLegacyTools reports whether a worker's ToolModesHeader accepts legacy mode.
// An absent header represents an older worker that speaks legacy only.
func SupportsLegacyTools(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	for part := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(part) == string(ToolModeLegacy) {
			return true
		}
	}
	return false
}

// ParseToolMode normalizes ToolModeHeader, defaulting absent or unknown values to legacy (never 409).
func ParseToolMode(raw string) ToolMode {
	if strings.TrimSpace(raw) == string(ToolModeCore) {
		return ToolModeCore
	}
	return ToolModeLegacy
}

type computeCoreReadyKey struct{}
type workerToolModesKey struct{}

// WithComputeCoreReady attaches the compute box's positive core-tools readiness flag to ctx.
func WithComputeCoreReady(ctx context.Context, ready bool) context.Context {
	return context.WithValue(ctx, computeCoreReadyKey{}, ready)
}

// ComputeCoreReady reports whether ctx carries positive compute readiness for core tools.
func ComputeCoreReady(ctx context.Context) bool {
	v, _ := ctx.Value(computeCoreReadyKey{}).(bool)
	return v
}

// WithWorkerToolModes attaches the worker's advertised ToolModesHeader to ctx.
func WithWorkerToolModes(ctx context.Context, raw string) context.Context {
	return context.WithValue(ctx, workerToolModesKey{}, raw)
}

// WorkerToolModes reads the worker's advertised ToolModesHeader from ctx.
func WorkerToolModes(ctx context.Context) string {
	v, _ := ctx.Value(workerToolModesKey{}).(string)
	return v
}

// FormatEndPosts encodes engine-verified end-turn post IDs for EndPostsHeader.
func FormatEndPosts(ids []EventID) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			parts = append(parts, string(id))
		}
	}
	return strings.Join(parts, ",")
}

// ParseEndPosts decodes EndPostsHeader into non-empty EventIDs.
func ParseEndPosts(raw string) []EventID {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var ids []EventID
	for part := range strings.SplitSeq(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			ids = append(ids, EventID(part))
		}
	}
	return ids
}

// ToolRequest is one call of a box's workspace tools (read, write, edit, bash, job) as a model harness makes it, wherever
// the model runs. It names no box, folder or rights: whoever dispatches it adds a ToolScope from the conversation's binding,
// so a harness cannot choose where a call runs.
type ToolRequest struct {
	// Turn is the turn the call belongs to. A box remembers which running jobs a turn already read, so a second output check
	// answers at once. A harness that runs no engine turn (a workflow worker) names each run of its agent itself.
	Turn TurnID `json:"turn"`
	Call string `json:"call"` // the harness's ID of the call, unique in the turn
	// Root is the call the model made that this one runs under: itself for a direct call, the script's call for a codemode
	// script's nested call. A command started by bash carries it, so what it posts is linked to the model's call.
	Root string          `json:"root,omitempty"`
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
	// ImageResize is the model's image limit, which read shrinks an image to. Nil keeps the box's default.
	ImageResize *ImageResize `json:"imageResize,omitempty"`
	// TextOnly is a model that takes no images: read says the image it returns is left out of the model's request.
	TextOnly bool `json:"textOnly,omitempty"`
	// CanEndTurn is carried out-of-band via CanEndTurnHeader on /v1/tool.call (and ComputeCall.CanEndTurn to boxes)
	// so older strict /v1/tool.call decoders never reject ordinary bash calls.
	CanEndTurn bool `json:"-"`
}

// ImageResize is the largest image a model takes.
type ImageResize struct {
	MaxWidth    int `json:"maxWidth,omitempty"`
	MaxHeight   int `json:"maxHeight,omitempty"`
	MaxBytes    int `json:"maxBytes,omitempty"` // of the base64-encoded image
	JPEGQuality int `json:"jpegQuality,omitempty"`
}

// ToolScope is where a call runs in its box, set from the conversation's binding.
type ToolScope struct {
	Dir    string `json:"dir"`              // where a relative path or cwd starts: the session's checkout, or a worker's tree
	Worker bool   `json:"worker,omitempty"` // a workflow worker, which nothing wakes: job output waits for the job's end
	// Tools are the only tools its user may call, such as an agent's AgentTools or AgentReadOnlyTools. Nil is a session's
	// own: read, write, edit, bash and job.
	Tools []string `json:"tools,omitempty"`
	// Agent is the workflow agent turn whose calls these are, when its grant lets it post to its parent: its post tool goes
	// to that turn alone.
	Agent AgentID `json:"agent,omitempty"`
}

// ToolResult is what a workspace tool call returned.
type ToolResult struct {
	Content []ToolContent `json:"content,omitempty"`
	// Details are what the tool records beside its result, such as an edit's diff.
	Details json.RawMessage `json:"details,omitempty"`
	// Structured is the machine-readable result a codemode script reads.
	Structured json.RawMessage `json:"structured,omitempty"`
	// IsError marks a result the tool returned as a failure, its content saying why.
	IsError bool `json:"isError,omitempty"`
	// Error is a call that failed with no result: bad arguments, a refusal, a cancelled wait. The harness reports it as its
	// own tool error.
	Error string `json:"error,omitempty"`
	// EndPosts and TaskCompleted are carried out-of-band via HTTP side headers so strict older /v1/compute.answer
	// and /v1/tool.call decoders stay compatible across rollbacks.
	EndPosts      []EventID `json:"-"`
	TaskCompleted TurnID    `json:"-"`
}

// ToolContent is one block of a result: text, or an image with its bytes, base64-encoded.
type ToolContent struct {
	Type     string `json:"type"` // "text" or "image"
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// MethodComputeAnswer is a box's answer to a ComputeCall.
const MethodComputeAnswer Method = "compute.answer"

// ComputeCall asks a box's compute to do one thing for a model harness that runs elsewhere: exactly one of Tool, Cancel,
// StepAside, Files, Attach, Jobs, Context and MCP. The engine sets every field from the conversation's binding; the box answers with
// compute.answer naming ID.
type ComputeCall struct {
	ID        string    `json:"id"`
	Workspace string    `json:"workspace"` // the compute process the call is for; another refuses it, as replaced
	Scope     ToolScope `json:"scope"`     // an empty Dir is the session's own checkout
	Turn      TurnID    `json:"turn"`
	// Tool runs a workspace tool. A box runs one (Turn, Call) once: a call sent again gets the result of the first.
	Tool *ToolRequest `json:"tool,omitempty"`
	// CanEndTurn carries the worker's CanEndTurnHeader opt-in for direct PiG bash calls.
	CanEndTurn bool `json:"canEndTurn,omitempty"`
	// Cancel stops waiting for the turn's tool call of that Call, as a stopped turn does: a command it started goes on as a job.
	Cancel string `json:"cancel,omitempty"`
	// StepAside moves the box's foreground commands to the background for a message the harness took.
	StepAside *Interrupt `json:"stepAside,omitempty"`
	Files     []string   `json:"files,omitempty"` // the paths whose bytes a model's prompt shows
	// Attach stores an input's files in compute, where the tools read them.
	Attach *TurnInput `json:"attach,omitempty"`
	// Jobs ends the turn in compute: the turn's calls still running stop waiting, as a stopped turn's do, and the answer names
	// the jobs running once they have ended. Every call that went out before it has then ended or become a job.
	Jobs bool `json:"jobs,omitempty"`
	// Context reads the checkout's prompt sections: its AGENTS.md files, the box's skills and the folder tools start in.
	Context bool `json:"context,omitempty"`
	// MCP hands one JSON-RPC message, never a batch, to a room MCP server the box started. Only one that starts a server's
	// session, MCPBootstrap's methods alone, comes outside a turn, and the box keeps no record of it.
	MCP *ComputeMCP `json:"mcp,omitempty"`
}

// ComputeMCP is a body for the room MCP server named Server, as the runtime sent it.
type ComputeMCP struct {
	Server  string          `json:"server"`
	Binding string          `json:"binding,omitempty"`
	Body    json.RawMessage `json:"body"`
}

// ComputeAnswerRequest answers one ComputeCall. Error is a call the box refused; otherwise the field of the call's kind holds
// the answer.
type ComputeAnswerRequest struct {
	ID        string            `json:"id"`
	Workspace string            `json:"workspace"`
	Error     *Error            `json:"error,omitempty"`
	Tool      *ToolResult       `json:"tool,omitempty"`
	Files     map[string][]byte `json:"files,omitempty"`
	Attach    *TurnInput        `json:"attach,omitempty"`
	Jobs      []ShellJobID      `json:"jobs,omitempty"`
	HostJobs  []ShellJobID      `json:"hostJobs,omitempty"`
	Context   []ContextSection  `json:"context,omitempty"`
	// MCP is the JSON-RPC answer to an MCP call's message; a notification has none.
	MCP json.RawMessage `json:"mcp,omitempty"`
}
type ComputeAnswerResponse struct{}

func (ComputeCall) BoxMessageType() BoxMessageType { return "compute.call" }
func (ComputeCall) isBoxMessageBody()              {}

// ComputeFilesRequest asks for the bytes of compute files a prompt shows, for the turn its route is pinned to.
type ComputeFilesRequest struct {
	Paths []string `json:"paths"`
}

// ComputeFilesResponse holds each file that could be read. A missing or unreadable one is left out.
type ComputeFilesResponse struct {
	Files map[string][]byte `json:"files"`
}

// ComputeContextResponse is the compute checkout's prompt sections, in PiG's names and text, which replace a runtime's own.
type ComputeContextResponse struct {
	Sections []ContextSection `json:"sections"`
}
