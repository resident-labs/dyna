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

// mcpProblemBytes bounds what a refused MCP call says, so no diagnostic of a server's is passed on whole.
const mcpProblemBytes = 4 << 10

// mcp answers an MCP call's body: the one place its answer takes the form compute.answer carries, and is bounded. An answer
// larger than a runtime takes, a result or an error alike, is replaced by one saying its outcome is unknown; when even that
// cannot name the request's ID within the bound, or the call is refused, a short refusal says so.
func (s *Server) mcp(ctx, box context.Context, call contract.ComputeMCP) (json.RawMessage, *contract.Error) {
	response, problem := s.mcpResponse(ctx, box, call)
	if problem != nil {
		if len(problem.Message) > mcpProblemBytes {
			problem = &contract.Error{Code: problem.Code, Message: "the MCP call failed with a diagnostic too large to show, so its outcome is unknown"}
		}
		return nil, problem
	}
	if response == nil {
		return nil, nil
	}
	// wire writes a response as compute.answer carries it, an embedded json.RawMessage: compact and HTML-escaped, which only
	// grows it. It reports false for one larger than a runtime takes.
	wire := func(response *jsonrpc.Response) (json.RawMessage, bool) {
		data, err := jsonrpc.EncodeMessage(response)
		if err != nil || len(data) > mcpAnswerBytes {
			return nil, false
		}
		data, err = json.Marshal(json.RawMessage(data))
		return data, err == nil && len(data) <= mcpAnswerBytes
	}
	if data, ok := wire(response); ok {
		return data, nil
	}
	if data, ok := wire(&jsonrpc.Response{ID: response.ID, Error: &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("the answer is larger than the %d bytes a runtime takes, so it is not shown and the outcome is unknown", mcpAnswerBytes)}}); ok {
		return data, nil
	}
	return nil, &contract.Error{Code: contract.ErrUnavailable, Message: "no answer naming the request's ID fits what a runtime takes, so the outcome is unknown"}
}

// mcpResponse is the JSON-RPC response to an MCP call's body, one message, from the room server it names; or none, for a
// notification or a response. The box's own session with the server answers initialize, so a runtime never holds a session
// of the server's; tools/list and tools/call go to the server, and any other method is not one this gateway has. ctx is the
// call's, box the box's, which a command server runs for.
func (s *Server) mcpResponse(ctx, box context.Context, call contract.ComputeMCP) (*jsonrpc.Response, *contract.Error) {
	message, err := jsonrpc.DecodeMessage(call.Body)
	if err != nil {
		return nil, &contract.Error{Code: contract.ErrInvalid, Message: "an MCP body is one JSON-RPC message: " + err.Error()}
	}
	session, err := s.upstream(ctx, box, call.Server)
	if err != nil {
		return nil, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("MCP server %s did not start: %v", call.Server, err)}
	}
	request, ok := message.(*jsonrpc.Request)
	if !ok || !request.IsCall() {
		return nil, nil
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
		response.Error = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the call stopped waiting before the server answered, so the outcome is unknown"}
	case err != nil:
		response.Error = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: err.Error()}
	default:
		if response.Result, err = json.Marshal(result); err != nil {
			return nil, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
		}
	}
	return response, nil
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
