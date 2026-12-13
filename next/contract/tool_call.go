package contract

import "encoding/json"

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
	Dir      string  `json:"dir"`              // where a relative path or cwd starts: the session's checkout, or a worker's tree
	Worker   bool    `json:"worker,omitempty"` // a workflow worker, which nothing wakes: job output waits for the job's end
	ReadOnly bool    `json:"readOnly,omitempty"`
	Agent    AgentID `json:"agent,omitempty"`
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
}

// ToolContent is one block of a result: text, or an image with its bytes, base64-encoded.
type ToolContent struct {
	Type     string `json:"type"` // "text" or "image"
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}
