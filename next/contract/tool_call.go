package contract

import (
	"context"
	"encoding/json"
	"slices"
)

// Side headers carry verified receipts and compute readiness.
const (
	TaskCompletedHeader    = "X-Dyna-Task-Completed"
	ComputeReadyHeader     = "X-Dyna-Compute-Ready"
	ComputeReadyValue      = "core"
	ComputeFailureHeader   = "X-Dyna-Compute-Failure"
	ComputeWorkspaceHeader = "X-Dyna-Compute-Workspace"
	ComputeRecoveryHeader  = "X-Dyna-Compute-Recovery"
	// CodemodeHeader is "on" on a box's channel request when the box can run exec, and on a runtime's when it has exec.
	// The engine answers a runtime with "on" or "off": whether a program started now would have exec.
	CodemodeHeader = "X-Dyna-Codemode"
	// AgentCodemodeHeader is "on" on a box's channel request when the box can run exec for workflow agents too.
	AgentCodemodeHeader = "X-Dyna-Agent-Codemode"
)

// CoreTools are the five workspace tools exposed by core-tools-only sessions.
var CoreTools = []string{"read", "write", "edit", "bash", "job"}

type computeCoreReadyKey struct{}

type computeFailure struct {
	workspace, reason string
	recovered         <-chan struct{}
}

// WithComputeFailure scopes a failed probe to the workspace generation that made it.
func WithComputeFailure(ctx context.Context, workspace, reason string, recovered <-chan struct{}) context.Context {
	return context.WithValue(ctx, computeCoreReadyKey{}, computeFailure{workspace, reason, recovered})
}

func ComputeFailureOf(ctx context.Context) (workspace, reason string, recovered <-chan struct{}) {
	failure, _ := ctx.Value(computeCoreReadyKey{}).(computeFailure)
	return failure.workspace, failure.reason, failure.recovered
}

// WithComputeCoreReady attaches the compute box's positive core-tools readiness flag to ctx.
func WithComputeCoreReady(ctx context.Context, ready bool) context.Context {
	return context.WithValue(ctx, computeCoreReadyKey{}, ready)
}

// ComputeCoreReady reports whether ctx carries positive compute readiness for core tools.
func ComputeCoreReady(ctx context.Context) bool {
	v, _ := ctx.Value(computeCoreReadyKey{}).(bool)
	return v
}

type codemodeKey struct{}

// CodemodeSupport is whose exec calls a box said it can run. A box from before codemode runs none.
type CodemodeSupport struct{ Session, Agents bool }

// WithCodemode records what the connecting box can run.
func WithCodemode(ctx context.Context, can CodemodeSupport) context.Context {
	return context.WithValue(ctx, codemodeKey{}, can)
}

// Codemode reports what the connecting box said it can run.
func Codemode(ctx context.Context) CodemodeSupport {
	can, _ := ctx.Value(codemodeKey{}).(CodemodeSupport)
	return can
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
	// own: read, write, edit, bash and job. Bash brings exec with it.
	Tools []string `json:"tools,omitempty"`
	// Agent is the workflow agent turn whose calls these are, when its grant lets it post to its parent: its post tool goes
	// to that turn alone.
	Agent AgentID `json:"agent,omitempty"`
}

// Granted are the tools the scope names, or a session's own.
func (s ToolScope) Granted() []string {
	if s.Tools == nil {
		return CoreTools
	}
	return s.Tools
}

// Allows is the one check of a workspace call's tool. Exec does nothing that bash can't, so whoever has bash may call it.
func (s ToolScope) Allows(tool string) bool {
	if tool == ExecTool {
		tool = "bash"
	}
	return slices.Contains(s.Granted(), tool)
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
	// TaskCompleted is carried out-of-band via an HTTP side header so strict older /v1/compute.answer
	// and /v1/tool.call decoders stay compatible across rollbacks.
	TaskCompleted TurnID `json:"-"`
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
	// CanEndTurn is always set for a session's calls: a box older than the removal of post --end-turn refuses the flag
	// without it. Newer boxes ignore it.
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
