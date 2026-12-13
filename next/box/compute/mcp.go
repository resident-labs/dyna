package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/contract"
)

// mcpAnswerBytes bounds an MCP call's answer, as the runtime's request is bounded: well within what compute.answer carries.
const mcpAnswerBytes = 4 << 20

// mcpWait bounds starting a session with a room MCP server, and a call outside a turn, which no turn's end stops: no call
// waits longer on a server that never answers.
const mcpWait = time.Minute

// MCPServer is a room MCP server this box installed, which a runtime that runs elsewhere reaches through compute: by URL with
// its headers, or by a command run in the session's checkout.
type MCPServer struct {
	URL     string
	Headers map[string]string
	Command string
	Args    []string
}

// upstream is the box's one session with a room MCP server, which every runtime call to it shares: started by the first
// call, and again by the next once it ended. lock is held while it starts, and a caller that stops waiting leaves.
type upstream struct {
	lock    chan struct{}
	session *mcp.ClientSession
}

// headers adds a URL server's headers to each of its requests.
type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, value := range h {
		r.Header.Set(name, value)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// mcp answers an MCP call's body, one JSON-RPC message or a batch, from the room server it names. The box's own session
// with the server answers initialize, so a runtime never holds a session of the server's; tools/list and tools/call go to
// the server, and any other method is not one this gateway has. A body of notifications alone has no answer. ctx is the
// call's, box the box's, which a command server runs for.
func (s *Server) mcp(ctx, box context.Context, call contract.ComputeMCP) (json.RawMessage, *contract.Error) {
	messages := []json.RawMessage{call.Body}
	batch := bytes.HasPrefix(call.Body, []byte("["))
	if batch && json.Unmarshal(call.Body, &messages) != nil {
		return nil, &contract.Error{Code: contract.ErrInvalid, Message: "an MCP body is JSON-RPC messages"}
	}
	session, err := s.upstream(ctx, box, call.Server)
	if err != nil {
		return nil, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("MCP server %s did not start: %v", call.Server, err)}
	}
	var responses []*jsonrpc.Response
	for _, raw := range messages {
		message, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return nil, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
		}
		// A notification, initialized among them, or a response has no answer.
		request, ok := message.(*jsonrpc.Request)
		if !ok || !request.IsCall() {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result, err = mcpCall(ctx, request.Params, func(_ context.Context, params *mcp.InitializeParams) (*mcp.InitializeResult, error) {
				// The runtime's version, whose messages this gateway writes from the server's typed answers.
				started := session.InitializeResult()
				version := params.ProtocolVersion
				if version == "" {
					version = started.ProtocolVersion
				}
				return &mcp.InitializeResult{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, Instructions: started.Instructions, ProtocolVersion: version, ServerInfo: started.ServerInfo}, nil
			})
		case "ping":
			result, err = mcpCall(ctx, request.Params, func(ctx context.Context, params *mcp.PingParams) (struct{}, error) {
				return struct{}{}, session.Ping(ctx, params)
			})
		case "tools/list":
			result, err = mcpCall(ctx, request.Params, session.ListTools)
		case "tools/call":
			result, err = mcpCall(ctx, request.Params, session.CallTool)
		default:
			err = &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "a room MCP server gives runtimes its tools alone, so " + request.Method + " is not served"}
		}
		response := &jsonrpc.Response{ID: request.ID}
		var refused *jsonrpc.Error
		switch {
		case errors.As(err, &refused):
			response.Error = refused
		case err != nil && ctx.Err() != nil:
			response.Error = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the turn ended before the server answered, so whether the call ran is unknown"}
		case err != nil:
			response.Error = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: err.Error()}
		default:
			if response.Result, err = json.Marshal(result); err != nil {
				return nil, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
			}
		}
		responses = append(responses, response)
	}
	if len(responses) == 0 {
		return nil, nil
	}
	data, err := encodeMCP(responses, batch)
	if err == nil && len(data) > mcpAnswerBytes {
		// The server answered, so its calls ran, but the runtime takes no answer this large: none of it is shown.
		for _, response := range responses {
			response.Result, response.Error = nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("the server answered with %d bytes, more than the %d a runtime takes, so the answer is not shown: the call ran, and what it returned is unknown here", len(data), mcpAnswerBytes)}
		}
		data, err = encodeMCP(responses, batch)
	}
	if err != nil {
		return nil, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
	}
	return data, nil
}

// encodeMCP writes the answer to a body: one JSON-RPC message, or a batch.
func encodeMCP(responses []*jsonrpc.Response, batch bool) (json.RawMessage, error) {
	answers := make([]json.RawMessage, len(responses))
	for i, response := range responses {
		data, err := jsonrpc.EncodeMessage(response)
		if err != nil {
			return nil, err
		}
		answers[i] = data
	}
	if !batch {
		return answers[0], nil
	}
	return json.Marshal(answers)
}

// mcpCall decodes a request's params as P and calls fn with them. Numbers stay as sent, so a tool's arguments reach the
// server exactly.
func mcpCall[P, R any](ctx context.Context, raw json.RawMessage, fn func(context.Context, *P) (R, error)) (any, error) {
	params := new(P)
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(params); err != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
		}
	}
	return fn(ctx, params)
}

// upstream is the box's session with the room server named, started now when it has none.
func (s *Server) upstream(ctx, box context.Context, name string) (*mcp.ClientSession, error) {
	server, ok := s.MCP[name]
	if !ok {
		return nil, errors.New("this box has not installed it")
	}
	s.mu.Lock()
	if s.upstreams == nil {
		s.upstreams = map[string]*upstream{}
	}
	u := s.upstreams[name]
	if u == nil {
		u = &upstream{lock: make(chan struct{}, 1)}
		s.upstreams[name] = u
	}
	s.mu.Unlock()
	select {
	case u.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-u.lock }()
	if u.session != nil {
		return u.session, nil
	}
	// No server-sent stream: the gateway passes on no message the server starts.
	var transport mcp.Transport = &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: &http.Client{Transport: headers(server.Headers)}, DisableStandaloneSSE: true}
	if server.Command != "" {
		command := exec.CommandContext(box, server.Command, server.Args...)
		command.Dir = s.Dir
		transport = &mcp.CommandTransport{Command: command}
	}
	start, cancel := context.WithTimeout(ctx, mcpWait)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "dyna"}, nil).Connect(start, transport, nil)
	if err != nil {
		return nil, err
	}
	u.session = session
	go func() {
		_ = session.Wait()
		u.lock <- struct{}{}
		if u.session == session {
			u.session = nil
		}
		<-u.lock
	}()
	return session, nil
}
