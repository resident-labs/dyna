// Package sandboxmcp serves box-local file (read, write, edit) and shell (bash, job)
// tools over streamable HTTP MCP for agy sessions.
package sandboxmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/harness/agy"
)

// Tool is one tool declaration returned by tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Content is one MCP tool result block.
type Content = mcphttp.Content

// Result is an MCP tools/call result.
type Result = mcphttp.Result

// Server serves box-local file and shell tools over streamable HTTP MCP.
type Server struct {
	dir       string
	shell     *shell.Server
	reader    *shell.OutputReader
	tools     []Tool
	files     map[string]extension.ToolDefinition
	transport mcphttp.Transport
	agy       atomic.Pointer[agy.Harness]
}

// New creates a sandbox MCP server rooted at dir and backed by jobs.
func New(dir string, jobs *shell.Server) *Server {
	readDef := coding.CreateReadToolDefinition(dir, nil)
	writeDef := coding.CreateWriteToolDefinition(dir, nil)
	editDef := coding.CreateEditToolDefinition(dir, nil)
	files := map[string]extension.ToolDefinition{
		readDef.Name:  readDef,
		writeDef.Name: writeDef,
		editDef.Name:  editDef,
	}
	list := []Tool{
		{Name: readDef.Name, Description: readDef.Description, InputSchema: readDef.Parameters},
		{Name: writeDef.Name, Description: writeDef.Description, InputSchema: writeDef.Parameters},
		{Name: editDef.Name, Description: editDef.Description, InputSchema: editDef.Parameters},
		{Name: "bash", Description: shell.BashDescription, InputSchema: json.RawMessage(shell.BashParameters)},
		{Name: "job", Description: shell.JobDescription, InputSchema: json.RawMessage(shell.JobParameters)},
	}
	return &Server{
		dir:    dir,
		shell:  jobs,
		reader: &shell.OutputReader{},
		tools:  list,
		files:  files,
	}
}

// BindAgy enables native image delivery once agy has opened. The HTTP server
// already serves tool discovery during startup.
func (s *Server) BindAgy(h *agy.Harness) { s.agy.Store(h) }

// ResetTurn clears per-turn job output check state at the start of a new turn.
func (s *Server) ResetTurn() {
	s.reader.Reset()
}

// Tools returns the server's tool declarations.
func (s *Server) Tools() []Tool {
	return append([]Tool(nil), s.tools...)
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
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if def, ok := s.files[name]; ok {
		res, err := def.Execute(ctx, "", args, nil)
		if err != nil {
			return errResult(withEditShapeHint(name, err.Error()))
		}
		parts := make([]Content, 0, len(res.Content))
		for _, block := range res.Content {
			switch c := block.(type) {
			case ai.ImageContent:
				if name == "read" {
					// PiG's structured image for codemode repeats the native image and text note in full.
					res.StructuredContent = nil
					if sendImage != nil {
						receipt, err := sendImage(ctx, c.MimeType, c.Data)
						if err != nil {
							return errResult(err.Error())
						}
						parts = append(parts, Content{Type: "text", Text: receipt})
						continue
					}
				}
				parts = append(parts, Content{Type: "image", Data: c.Data, MimeType: c.MimeType})
			case ai.TextContent:
				text := c.Text
				if res.IsError {
					text = withEditShapeHint(name, text)
				}
				parts = append(parts, Content{Type: "text", Text: text})
			}
		}
		if len(parts) == 0 {
			parts = append(parts, Content{Type: "text", Text: ""})
		}
		return Result{Content: parts, IsError: res.IsError, StructuredContent: res.StructuredContent}
	}
	switch name {
	case "bash":
		var run shell.Run
		if err := json.Unmarshal(args, &run); err != nil {
			return errResult(err.Error())
		}
		if run.Host == "" && !filepath.IsAbs(run.Cwd) {
			run.Cwd = filepath.Join(s.dir, run.Cwd)
		}
		answer, err := s.shell.Run(ctx, run)
		if err != nil && ctx.Err() != nil {
			return errResult(shell.AbortedNote)
		}
		if err != nil {
			return errResult(err.Error())
		}
		text, structured, err := shell.FormatResult(answer, true)
		if err != nil {
			return errResult(err.Error())
		}
		return Result{Content: []Content{{Type: "text", Text: text}}, StructuredContent: structured}
	case "job":
		var call shell.JobCall
		if err := json.Unmarshal(args, &call); err != nil {
			return errResult(err.Error())
		}
		answer, err := s.reader.Job(s.shell, call)
		if err != nil {
			return errResult(err.Error())
		}
		var (
			text       string
			structured json.RawMessage
		)
		if result, ok := answer.(shell.Result); ok {
			text, structured, err = shell.FormatResult(result, false)
		} else {
			text, structured, err = shell.FormatJobs(answer.(shell.Jobs))
		}
		if err != nil {
			return errResult(err.Error())
		}
		return Result{Content: []Content{{Type: "text", Text: text}}, StructuredContent: structured}
	default:
		return errResult("Unknown tool. Valid tools: read, write, edit, bash, job")
	}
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
		Instructions: "Box-local file and shell tools: read, write, edit, bash, job.",
		Tools:        s.tools,
		ParseCall: func(params json.RawMessage) (func(context.Context) Result, bool) {
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
				return nil, false
			}
			return func(ctx context.Context) Result {
				return s.call(ctx, p.Name, p.Arguments, sendImage)
			}, true
		},
	})
}
