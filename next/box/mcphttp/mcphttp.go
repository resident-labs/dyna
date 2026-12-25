// Package mcphttp implements streamable HTTP MCP JSON-RPC 2.0 framing.
// Streamable HTTP framing follows T3 Code's McpHttpServer.ts at 15fe283 (MIT).
package mcphttp

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultCallTimeout bounds a single tools/call when Endpoint.Timeout is zero. A negative one sets no bound.
const DefaultCallTimeout = 600 * time.Second

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Response is a JSON-RPC 2.0 response envelope.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Content is one MCP tool result block.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// MarshalJSON keeps "text" on an empty text block, as MCP requires. Actions that print nothing return one.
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
	Meta              map[string]any  `json:"_meta,omitempty"`
}

// MCP requires structuredContent to be an object. PiG also uses Result
// in-process, where scalars are valid, so normalize only the HTTP wire copy.
func (r Result) wire() json.RawMessage {
	switch jsontext.Value(r.StructuredContent).Kind() {
	case jsontext.KindBeginObject, jsontext.KindInvalid:
		return marshal(r)
	case jsontext.KindNull:
		r.StructuredContent = nil
	case jsontext.KindString:
		// PiG reads mirror the text for codemode. Don't send it twice.
		var text string
		if len(r.Content) == 1 && r.Content[0].Type == "text" && json.Unmarshal(r.StructuredContent, &text) == nil && text == r.Content[0].Text {
			r.StructuredContent = nil
			break
		}
		fallthrough
	default:
		// Preserve distinct values under the same key the Python MCP SDK uses.
		r.StructuredContent = marshal(map[string]json.RawMessage{"result": r.StructuredContent})
	}
	return marshal(r)
}

// Endpoint describes one MCP surface served by Transport.
type Endpoint struct {
	Name         string
	Version      string
	Instructions string
	Tools        any
	Timeout      time.Duration
	ParseCall    func(params json.RawMessage) (run func(context.Context) Result, ok bool)
	CancelResult func(err error) Result
}

// Transport handles streamable HTTP MCP framing and in-flight request cancellation.
type Transport struct {
	mu      sync.Mutex
	pending map[string]context.CancelFunc
}

func marshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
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

func stream(ctx context.Context, w http.ResponseWriter, token json.RawMessage, run func(context.Context) Result, cancelResult func(error) Result) Result {
	sendProgress(w, token, 0)
	done := make(chan Result, 1)
	go func() { done <- run(ctx) }()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	progress := 0
	for {
		select {
		case out := <-done:
			return out
		case <-ctx.Done():
			if cancelResult != nil {
				return cancelResult(ctx.Err())
			}
			return Result{Content: []Content{{Type: "text", Text: ctx.Err().Error()}}, IsError: true}
		case <-tick.C:
			progress++
			sendProgress(w, token, progress)
		}
	}
}

// Serve handles one streamable HTTP MCP request for ep.
func (t *Transport) Serve(w http.ResponseWriter, r *http.Request, ep Endpoint) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req request
	// Leave room for the JSON-RPC envelope. The engine enforces each field's own limit.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	if err := dec.Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &RPCError{-32700, "Parse error."}})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &RPCError{-32600, "Invalid request."}})
		return
	}
	if len(req.ID) == 0 {
		if req.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				t.mu.Lock()
				cancel := t.pending[string(p.RequestID)]
				t.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := Response{JSONRPC: "2.0", ID: req.ID}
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
			Instructions:    ep.Instructions,
			ServerInfo: struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			}{ep.Name, ep.Version},
		})
	case "ping":
		resp.Result = json.RawMessage(`{}`)
	case "tools/list":
		resp.Result = marshal(struct {
			Tools any `json:"tools"`
		}{ep.Tools})
	case "tools/call":
		run, ok := ep.ParseCall(req.Params)
		if !ok {
			resp.Error = &RPCError{-32602, "Invalid tool call."}
			break
		}
		var meta struct {
			Meta struct {
				ProgressToken json.RawMessage `json:"progressToken"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(req.Params, &meta)
		timeout := ep.Timeout
		if timeout == 0 {
			timeout = DefaultCallTimeout
		}
		ctx, cancel := context.WithCancel(r.Context())
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(r.Context(), timeout)
		}
		t.mu.Lock()
		if t.pending == nil {
			t.pending = make(map[string]context.CancelFunc)
		}
		t.pending[string(req.ID)] = cancel
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			delete(t.pending, string(req.ID))
			t.mu.Unlock()
			cancel()
		}()
		if len(meta.Meta.ProgressToken) > 0 && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			resp.Result = stream(ctx, w, meta.Meta.ProgressToken, run, ep.CancelResult).wire()
			writeEvent(w, resp)
			return
		}
		resp.Result = run(ctx).wire()
	default:
		resp.Error = &RPCError{-32601, "Method not found."}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
