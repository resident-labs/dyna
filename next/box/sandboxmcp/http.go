// Package sandboxmcp serves the box's workspace tools over streamable HTTP MCP for ACP sessions, running each call through
// the box's tool executor as PiG's do.
package sandboxmcp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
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

// Server serves the workspace tools over streamable HTTP MCP.
type Server struct {
	search    func(context.Context, json.RawMessage) (string, error)
	tools     compute.Dispatcher
	turn      func() contract.TurnID
	list      []Tool
	names     string // the declared tools' names, comma-separated
	transport mcphttp.Transport
	agy       atomic.Pointer[agy.Harness]
	vision    atomic.Pointer[func() bool]
}

// New returns the server of the workspace tools names grants, nil for a session's own, whose calls tools runs in the turn
// the session runs now.
func New(tools compute.Dispatcher, turn func() contract.TurnID, names []string) *Server {
	var list []Tool
	var named []string
	for _, definition := range compute.Tools(false, names) {
		list = append(list, Tool{Name: definition.Name, Description: definition.Description, InputSchema: definition.Parameters})
		named = append(named, definition.Name)
	}
	return &Server{tools: tools, turn: turn, list: list, names: strings.Join(named, ", ")}
}

const coreBashDiscoveryNote = " Run Dyna orchestration (`dyna --help`), GitHub (`gh -R owner/repo ...`), and room MCP tools under `/box/mcp` (discover with `/box/mcp/search <query>`, inspect `<tool> --help`, invoke directly)."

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

// EnableSearch adds metadata lookup to an Antigravity endpoint before it
// starts serving. This tool never enters the workspace dispatcher.
func (s *Server) EnableSearch(search func(context.Context, json.RawMessage) (string, error)) {
	s.search = search
	s.list = append(s.list, Tool{Name: "tool_search", Description: "Rank tools by query, optionally within server. For full help give server and tool instead.", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"server":{"type":"string"},"tool":{"type":"string"}},"additionalProperties":false}`)})
	s.names = strings.TrimPrefix(s.names+", tool_search", ", ")
}

// BindAgy enables native image delivery once agy has opened. The HTTP server
// already serves tool discovery during startup.
func (s *Server) BindAgy(h *agy.Harness) { s.agy.Store(h) }

// BindImageCheck prevents the CLI from describing a tool result with a
// different model when the selected model cannot see images itself.
func (s *Server) BindImageCheck(allowed func() bool) { s.vision.Store(&allowed) }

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

func (s *Server) call(ctx context.Context, name string, args json.RawMessage, sendImage agy.ImageSender) Result {
	if name == "tool_search" {
		text, err := s.search(ctx, args)
		if err != nil {
			return errResult(err.Error())
		}
		return Result{Content: []Content{{Type: "text", Text: text}}}
	}
	// An MCP call carries no ID of the model's, so each takes one of its own here, as the model's direct call.
	id := "mcp_" + rand.Text()
	result := s.tools.Call(ctx, contract.ToolRequest{Turn: s.turn(), Call: id, Root: id, Tool: name, Args: args})
	if result.Error != "" {
		return errResult(withEditShapeHint(name, result.Error))
	}
	parts := make([]Content, 0, len(result.Content))
	for _, block := range result.Content {
		switch block.Type {
		case "image":
			if allowed := s.vision.Load(); allowed != nil && !(*allowed)() {
				return errResult("image support is not confirmed for the selected model")
			}
			if name == "read" {
				// PiG's structured image for codemode repeats the native image and text note in full.
				result.Structured = nil
			}
			if name == "read" && sendImage != nil {
				receipt, err := sendImage(ctx, block.MimeType, block.Data)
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

// ServeHTTP serves the streamable HTTP MCP endpoint.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var sendImage agy.ImageSender
	if h := s.agy.Load(); h != nil {
		sendImage = h.SandboxRead()
	}
	s.transport.Serve(w, r, mcphttp.Endpoint{
		Name:         "sandbox",
		Version:      "1",
		Instructions: "Box-local file and shell tools: " + s.names + ".",
		Tools:        s.list,
		ParseCall: func(params json.RawMessage) (func(context.Context) Result, bool) {
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
				return nil, false
			}
			// A tool the server does not declare never reaches the executor, which refuses it too.
			if !slices.ContainsFunc(s.list, func(t Tool) bool { return t.Name == p.Name }) {
				return func(context.Context) Result { return errResult("Unknown tool. Valid tools: " + s.names) }, true
			}
			return func(ctx context.Context) Result {
				return s.call(ctx, p.Name, p.Arguments, sendImage)
			}, true
		},
	})
}
