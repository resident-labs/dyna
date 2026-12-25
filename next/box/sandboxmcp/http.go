// Package sandboxmcp serves an agent's tool list over streamable HTTP MCP for every harness.
package sandboxmcp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/ai"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
)

// Tool is one tool declaration returned by tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Meta        map[string]any  `json:"_meta,omitempty"`
}

// Content is one MCP tool result block.
type Content = mcphttp.Content

// Result is an MCP tools/call result.
type Result = mcphttp.Result

// Server serves a tool list over streamable HTTP MCP.
type Server struct {
	tools     []compute.Tool
	turn      func() contract.TurnID
	list      []Tool
	names     string // the declared tools' names, comma-separated
	transport mcphttp.Transport
	capture   atomic.Pointer[func() acp.Sandbox]
}

// New returns the server of an agent's tools, whose calls run in the turn the agent runs now.
func New(tools []compute.Tool, turn func() contract.TurnID) *Server {
	var list []Tool
	for _, tool := range tools {
		// PiG reads these (the fork's patch P28). An edit can depend on the text an earlier write or edit of a parallel batch left.
		meta := map[string]any{"ordered": tool.Name == "write" || tool.Name == "edit"}
		if tool.ConstrainedSampling != nil {
			meta["constrainedSampling"] = tool.ConstrainedSampling
		}
		list = append(list, Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters, Meta: meta})
	}
	return &Server{tools: tools, turn: turn, list: list, names: strings.Join(compute.Names(tools), ", ")}
}

// callTimeout leaves the length of a call to its harness and turn: a workflow agent's bash waits for its command, such as a
// long build, and never moves it to a job.
const callTimeout = 24 * time.Hour

const coreBashDiscoveryNote = " Run Dyna orchestration (`dyna --help`), GitHub (`gh -R owner/repo ...`), and room MCP tools under `/box/mcp` (discover with `/box/mcp/search <query>`, inspect `<tool> --help`, invoke directly). " + contract.SessionRecovery

// EnableCoreTools marks the five core sandbox tools for eager Antigravity loading
// and embeds self-contained CLI/MCP discovery guidance in the bash tool description
// so it survives automatic intra-turn compaction.
func (s *Server) EnableCoreTools() {
	for i := range s.list {
		if !slices.Contains(contract.CoreTools, s.list[i].Name) {
			continue
		}
		s.list[i].Meta["antigravity/alwaysLoad"] = true
		if s.list[i].Name == "bash" && !strings.Contains(s.list[i].Description, "/box/mcp/search") {
			s.list[i].Description += coreBashDiscoveryNote
		}
	}
}

// Bind makes this endpoint the harness's source of sandbox transcript events.
// The HTTP server already serves tool discovery during startup.
func (s *Server) Bind(h interface{ MirrorSandbox() func() acp.Sandbox }) {
	capture := h.MirrorSandbox()
	s.capture.Store(&capture)
}

// Tools returns the server's tool declarations.
func (s *Server) Tools() []Tool {
	return append([]Tool(nil), s.list...)
}

const editShapeHint = "\nExpected: {\"path\": \"...\", \"edits\": [{\"oldText\": \"...\", \"newText\": \"...\"}]}"

func withEditShapeHint(name, msg string) string {
	if name != "edit" {
		return msg
	}
	if strings.Contains(msg, "edits must contain at least one replacement") ||
		strings.Contains(msg, "oldText must not be empty") ||
		strings.Contains(msg, `Validation failed for tool "edit"`) {
		return msg + editShapeHint
	}
	return msg
}

func errResult(msg string) Result {
	return Result{Content: []Content{{Type: "text", Text: msg}}, IsError: true}
}

func (s *Server) call(ctx context.Context, tool compute.Tool, req contract.ToolRequest, sandbox acp.Sandbox) (Result, json.RawMessage) {
	if req.Turn == "" || sandbox.Start != nil && !sandbox.Start(req) {
		return errResult(harness.ErrNoTurn.Error()), nil
	}
	// A call refused for its arguments is still in the transcript.
	var result contract.ToolResult
	if args, err := arguments(tool, req.Args); err != nil {
		result.Error = err.Error()
	} else {
		req.Args = args
		result = tool.Run(ctx, req)
	}
	details := result.Details
	wire := response(ctx, req.Tool, result, sandbox)
	if sandbox.Finish != nil {
		// A refusal (including a model that cannot take the image) is a
		// failed call, not a successful preview. Otherwise mirror compute's
		// original blocks, never the native-image receipt sent to the CLI.
		if wire.IsError {
			result = contract.ToolResult{IsError: true}
			for _, part := range wire.Content {
				result.Content = append(result.Content, contract.ToolContent(part))
			}
		}
		sandbox.Finish(req, result)
	}
	return wire, details
}

func response(ctx context.Context, name string, result contract.ToolResult, sandbox acp.Sandbox) Result {
	if result.Error != "" {
		return errResult(withEditShapeHint(name, result.Error))
	}
	parts := make([]Content, 0, len(result.Content))
	for _, block := range result.Content {
		switch block.Type {
		case "image":
			if sandbox.Vision != nil && !sandbox.Vision() {
				return errResult("image support is not confirmed for the selected model")
			}
			if name == "read" {
				// The structured image repeats the native image and text note in full.
				result.Structured = nil
			}
			if name == "read" && sandbox.SendImage != nil {
				receipt, err := sandbox.SendImage(ctx, block.MimeType, block.Data)
				if err != nil {
					return errResult(err.Error())
				}
				parts = append(parts, Content{Type: "text", Text: receipt})
				continue
			}
			parts = append(parts, Content{Type: "image", Data: block.Data, MimeType: block.MimeType})
		default:
			text := block.Text
			if result.IsError {
				text = withEditShapeHint(name, text)
			}
			parts = append(parts, Content{Type: "text", Text: text})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, Content{Type: "text", Text: ""})
	}
	return Result{Content: parts, IsError: result.IsError, StructuredContent: result.Structured}
}

// arguments fits args to the tool's schema and refuses what does not fit, as PiG's agent loop does. The box may
// prepare them again, which changes nothing.
func arguments(tool compute.Tool, args json.RawMessage) (json.RawMessage, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if tool.PrepareArguments != nil {
		var err error
		if args, err = tool.PrepareArguments(args); err != nil {
			return nil, err
		}
	}
	return ai.ValidateToolArgumentsJSON(tool.Name, tool.Parameters, args)
}

// ServeHTTP serves the streamable HTTP MCP endpoint.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	turn := s.turn()
	var sandbox acp.Sandbox
	if capture := s.capture.Load(); capture != nil {
		sandbox = (*capture)()
	}
	s.transport.Serve(w, r, mcphttp.Endpoint{
		Name:         "sandbox",
		Version:      "1",
		Instructions: "Your tools: " + s.names + ".",
		Tools:        s.list,
		Timeout:      callTimeout,
		ParseCall: func(params json.RawMessage) (func(context.Context) Result, bool) {
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
				Meta      struct {
					CallID string `json:"callId"`
				} `json:"_meta"`
			}
			if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
				return nil, false
			}
			i := slices.IndexFunc(s.tools, func(t compute.Tool) bool { return t.Name == p.Name })
			if i < 0 {
				return func(context.Context) Result { return errResult("Unknown tool. Valid tools: " + s.names) }, true
			}
			return func(ctx context.Context) Result {
				id := cmp.Or(p.Meta.CallID, "mcp_"+rand.Text())
				result, details := s.call(ctx, s.tools[i], contract.ToolRequest{Turn: turn, Call: id, Root: id, Tool: p.Name, Args: p.Arguments}, sandbox)
				if p.Meta.CallID != "" && details != nil {
					result.Meta = map[string]any{"details": details}
				}
				return result
			}, true
		},
	})
}
