// Package sandboxmcp serves box-local file (read, write, edit) and shell (bash, job)
// tools over streamable HTTP MCP for agy sessions.
package sandboxmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/shell"
)

const callTimeout = 600 * time.Second

const (
	bashDescription = "Run bash here or on a granted host. After 30 s or a message from the owner or an ancestor, the command continues as a job. A host job keeps running through a box refresh or harness switch, but its job handle is gone; the engine reports its result. Don't detach it (nohup, setsid, disown or trailing &): Dyna loses it. Sleep-only commands, even followed by echo or true, are refused. bash -c puts the command in the process list; pkill -f can kill that shell too.\nOutput shows up to the last 12 KiB and names a file with the full output when cut. Narrow searches (rg -l for paths, -n for lines, -c for counts) or page with read. After a failed commit hook, fix, stage and retry; don't amend. Never bypass hooks or signing without explicit owner approval."
	bashParameters  = `{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string","description":"What the command is for, as its title in the Jobs list"},"cwd":{"type":"string"},"host":{"type":"string"},"timeout":{"type":"integer","description":"Seconds, not milliseconds, before the command is stopped, at most 7200. A host run stops at 600 by default"}},"required":["command"]}`
	jobDescription  = "Dyna wakes you when a job ends, at 5, 15 and 30 minutes then hourly, and once after 5 minutes with no output or activity. Check output before judging progress.\noutput: new text since the last read (up to 12 KiB; full output saved to a file). Waits up to 30 s, or until completion or a message. After a still-running result, another check that turn doesn't wait or consume output; it works normally next turn or when finished.\nstop: stop the job's process group."
	jobParameters   = `{"type":"object","properties":{"action":{"type":"string","enum":["output","stop","list"]},"job":{"type":"string"}},"required":["action"]}`
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Tool is one tool declaration returned by tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Content is one MCP tool result block.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// MarshalJSON keeps "text" on an empty text block, as MCP requires.
func (c Content) MarshalJSON() ([]byte, error) {
	if c.Type == "text" {
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{c.Type, c.Text})
	}
	type block Content
	return json.Marshal(block(c))
}

// Result is an MCP tools/call result.
type Result struct {
	Content           []Content       `json:"content"`
	IsError           bool            `json:"isError,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Meta      struct {
		ProgressToken json.RawMessage `json:"progressToken"`
	} `json:"_meta"`
}

// Server serves box-local file and shell tools over streamable HTTP MCP.
type Server struct {
	dir     string
	shell   *shell.Server
	reader  *shell.OutputReader
	tools   []Tool
	files   map[string]extension.ToolDefinition
	mu      sync.Mutex
	pending map[string]context.CancelFunc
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
		{Name: "bash", Description: bashDescription, InputSchema: json.RawMessage(bashParameters)},
		{Name: "job", Description: jobDescription, InputSchema: json.RawMessage(jobParameters)},
	}
	return &Server{
		dir:     dir,
		shell:   jobs,
		reader:  &shell.OutputReader{},
		tools:   list,
		files:   files,
		pending: make(map[string]context.CancelFunc),
	}
}

// ResetTurn clears per-turn job output check state at the start of a new turn.
func (s *Server) ResetTurn() {
	s.reader.Reset()
}

// Tools returns the server's tool declarations.
func (s *Server) Tools() []Tool {
	return append([]Tool(nil), s.tools...)
}

func marshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

func errResult(msg string) Result {
	return Result{Content: []Content{{Type: "text", Text: msg}}, IsError: true}
}

func (s *Server) call(ctx context.Context, name string, args json.RawMessage) Result {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if def, ok := s.files[name]; ok {
		res, err := def.Execute(ctx, "", args, nil)
		if err != nil {
			return errResult(err.Error())
		}
		parts := make([]Content, 0, len(res.Content))
		for _, block := range res.Content {
			switch c := block.(type) {
			case ai.ImageContent:
				parts = append(parts, Content{Type: "image", Data: c.Data, MimeType: c.MimeType})
			case ai.TextContent:
				parts = append(parts, Content{Type: "text", Text: c.Text})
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

func writeEvent(w http.ResponseWriter, value any) {
	_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", marshal(value))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func sendProgress(w http.ResponseWriter, token json.RawMessage, count int) {
	notice := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  struct {
			ProgressToken json.RawMessage `json:"progressToken"`
			Progress      int             `json:"progress"`
		} `json:"params"`
	}{JSONRPC: "2.0", Method: "notifications/progress"}
	notice.Params.ProgressToken, notice.Params.Progress = token, count
	writeEvent(w, notice)
}

func (s *Server) stream(ctx context.Context, w http.ResponseWriter, p callParams) Result {
	sendProgress(w, p.Meta.ProgressToken, 0)
	done := make(chan Result, 1)
	go func() { done <- s.call(ctx, p.Name, p.Arguments) }()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	progress := 0
	for {
		select {
		case out := <-done:
			return out
		case <-ctx.Done():
			return errResult(ctx.Err().Error())
		case <-tick.C:
			progress++
			sendProgress(w, p.Meta.ProgressToken, progress)
		}
	}
}

// ServeHTTP serves the streamable HTTP MCP endpoint.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	if err := dec.Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "Parse error."}})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "Invalid request."}})
		return
	}
	if len(req.ID) == 0 {
		if req.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				s.mu.Lock()
				cancel := s.pending[string(p.RequestID)]
				s.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		resp.Result = marshal(struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools struct{} `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
			Instructions string `json:"instructions"`
		}{
			ProtocolVersion: p.ProtocolVersion,
			Instructions:    "Box-local file and shell tools: read, write, edit, bash, job.",
			ServerInfo: struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			}{"sandbox", "1"},
		})
	case "ping":
		resp.Result = json.RawMessage(`{}`)
	case "tools/list":
		resp.Result = marshal(struct {
			Tools []Tool `json:"tools"`
		}{s.tools})
	case "tools/call":
		var p callParams
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			resp.Error = &rpcError{-32602, "Invalid tool call."}
			break
		}
		ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
		s.mu.Lock()
		s.pending[string(req.ID)] = cancel
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.pending, string(req.ID))
			s.mu.Unlock()
			cancel()
		}()
		if len(p.Meta.ProgressToken) > 0 && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			resp.Result = marshal(s.stream(ctx, w, p))
			writeEvent(w, resp)
			return
		}
		resp.Result = marshal(s.call(ctx, p.Name, p.Arguments))
	default:
		resp.Error = &rpcError{-32601, "Method not found."}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
