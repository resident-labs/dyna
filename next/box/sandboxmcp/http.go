// Package sandboxmcp serves an agent's tool list over streamable HTTP MCP for every harness.
package sandboxmcp

import (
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
	pig       bool
}

// New returns the server of an agent's tools, whose calls run in the turn the agent runs now.
func New(tools []compute.Tool, turn func() contract.TurnID) *Server {
	var list []Tool
	for _, tool := range tools {
		list = append(list, Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters})
	}
	return &Server{tools: tools, turn: turn, list: list, names: strings.Join(compute.Names(tools), ", ")}
}

// ServePiG serves PiG, whose calls name their own ID, have their arguments checked here and run without a time limit, and
// whose results carry the tool's details (the fork's patch P28).
func (s *Server) ServePiG() {
	s.pig = true
	for i, tool := range s.tools {
		// An edit can depend on the text an earlier write or edit of a parallel batch left.
		s.list[i].Meta = map[string]any{"ordered": tool.Name == "write" || tool.Name == "edit"}
		if tool.ConstrainedSampling != nil {
			s.list[i].Meta["constrainedSampling"] = tool.ConstrainedSampling
		}
	}
}

const coreBashDiscoveryNote = " Run Dyna orchestration (`dyna --help`), GitHub (`gh -R owner/repo ...`), and room MCP tools under `/box/mcp` (discover with `/box/mcp/search <query>`, inspect `<tool> --help`, invoke directly). " + contract.SessionRecovery

// EnableCoreTools marks the five core sandbox tools for eager Antigravity loading
// and embeds self-contained CLI/MCP discovery guidance in the bash tool description
// so it survives automatic intra-turn compaction.
func (s *Server) EnableCoreTools() {
	for i := range s.list {
		if !slices.Contains(contract.CoreTools, s.list[i].Name) {
			continue
		}
		if s.list[i].Meta == nil {
			s.list[i].Meta = map[string]any{}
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
		strings.Contains(msg, "invalid params: json: cannot unmarshal") {
		return msg + editShapeHint
	}
	return msg
}

func errResult(msg string) Result {
	return Result{Content: []Content{{Type: "text", Text: msg}}, IsError: true}
}

func (s *Server) call(ctx context.Context, tool compute.Tool, req contract.ToolRequest, sandbox acp.Sandbox) Result {
	if req.Turn == "" || sandbox.Start != nil && !sandbox.Start(req) {
		return errResult(harness.ErrNoTurn.Error())
	}
	result := tool.Run(ctx, req)
	wire := response(ctx, req.Tool, result, sandbox)
	if len(result.Details) > 0 && s.pig {
		wire.Meta = map[string]any{"details": result.Details}
	}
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
	return wire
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

// arguments fits args to the tool's schema and refuses what does not fit, as PiG's agent loop does for a tool of its own.
func arguments(tool compute.Tool, args json.RawMessage) (json.RawMessage, error) {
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
	var timeout time.Duration
	if s.pig {
		timeout = -1
	}
	s.transport.Serve(w, r, mcphttp.Endpoint{
		Name:         "sandbox",
		Version:      "1",
		Instructions: "Your tools: " + s.names + ".",
		Tools:        s.list,
		Timeout:      timeout,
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
				id := p.Meta.CallID
				if s.pig {
					var err error
					if p.Arguments, err = arguments(s.tools[i], p.Arguments); err != nil {
						return errResult(err.Error())
					}
				} else {
					id = "mcp_" + rand.Text()
				}
				return s.call(ctx, s.tools[i], contract.ToolRequest{Turn: turn, Call: id, Root: id, Tool: p.Name, Args: p.Arguments}, sandbox)
			}, true
		},
	})
}
