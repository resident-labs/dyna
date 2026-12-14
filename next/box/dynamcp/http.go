package dynamcp

// Streamable HTTP framing follows T3 Code's McpHttpServer.ts at 15fe283 (MIT).
import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

type Content = mcphttp.Content
type Result = mcphttp.Result

type callParams struct {
	Name      string                     `json:"name"`
	Arguments map[string]json.RawMessage `json:"arguments"`
	// compact is set for the agy endpoint, which answers the action help itself.
	compact bool
}

// Forward makes a single box-socket API request and returns its typed error unchanged.
type Forward func(context.Context, contract.Method, []byte) ([]byte, *contract.Error)
type Local func(context.Context, tools.BoxHandler, []byte) (Result, *contract.Error)

type Server struct {
	// OnHelp observes successful local help actions on the compact surface.
	OnHelp    func(string)
	list      []Tool
	names     string
	actions   map[string]map[string]action
	route     route
	remote    Remote // set on a server whose calls run elsewhere; its route is then unused
	transport mcphttp.Transport
	agy       surface
	completed atomic.Pointer[contract.TurnID]
}

// TaskCompleted reports only a successful goal.done acknowledgement on this
// harness's private MCP server, including calls nested inside codemode.
func (s *Server) TaskCompleted(turn contract.TurnID) bool {
	id := s.completed.Load()
	return id != nil && *id == turn
}

// route is where a call's work goes: the session's API, the box's own tools, and the files a call names.
type route struct {
	forward  Forward
	local    Local
	preparer post.Preparer
	// workspace, in the engine, runs a call that reads the box's files or drives its desktop in the session's box, as it
	// came. Nil runs every call here.
	workspace func(context.Context) Result
}

// Remote runs one call of a Dyna tool for a harness outside the box. req names the tool mcp__dyna__<tool>, the harness's
// ID of this invocation as Call and the model's call it runs under as Root, empty when the harness gave none; its args
// name the action and carry no reserved argument. Its Turn is the caller's to set.
type Remote func(ctx context.Context, req contract.ToolRequest) contract.ToolResult

func New(forward Forward, local Local, preparer post.Preparer, discordEnabled ...bool) (*Server, error) {
	list, actions, err := registry()
	if err != nil {
		return nil, err
	}
	if len(discordEnabled) == 0 || !discordEnabled[0] {
		kept := list[:0]
		for _, tool := range list {
			if tool.Name != "discord" {
				kept = append(kept, tool)
			}
		}
		list = kept
		delete(actions, "discord")
	}
	names := make([]string, 0, len(list))
	for _, tool := range list {
		names = append(names, tool.Name)
	}
	s := &Server{list: list, names: strings.Join(names, ", "), actions: actions, route: route{forward: forward, local: local, preparer: preparer}}
	s.agy = s.agySurface()
	return s, nil
}

// NewRemote returns the Dyna server of a harness that runs outside the session's box: it declares the same tools and agy
// listing and answers the agy help itself, and every call runs through remote.
func NewRemote(remote Remote, discordEnabled bool) (*Server, error) {
	s, err := New(nil, nil, post.Preparer{}, discordEnabled)
	if err != nil {
		return nil, err
	}
	s.remote = remote
	return s, nil
}

// Description names the areas from the same registry as tools/list. It ranks the dyna tools in tool_search and answers
// describeNamespace(); the system prompt names the tools themselves, in deferred_tools.
func (s *Server) Description() string {
	return "Dyna tools cover " + s.names + ". A script calls one as tools.mcp__dyna__<name>."
}

// Tools returns the full declarations visible to this session.
func (s *Server) Tools() []Tool { return slices.Clone(s.list) }

// Tool is a tool's declaration as tools/list gives it.
func (s *Server) Tool(name string) (Tool, bool) {
	for _, tool := range s.list {
		if tool.Name == name {
			return tool, true
		}
	}
	return Tool{}, false
}

// Call runs a tool for a caller in the box agent's own process, as tools/call does, with the same time limit.
func (s *Server) Call(ctx context.Context, name string, arguments map[string]json.RawMessage) Result {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return s.call(ctx, callParams{Name: name, Arguments: arguments})
}

// ToolCall runs a harness's call of a Dyna tool, named mcp__dyna__<tool>, as Call does: a post or service send is linked to
// the model's call it runs under.
func (s *Server) ToolCall(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	return s.toolCall(ctx, s.route, req)
}

// engine is the server RunInEngine decodes with: the one registry, Discord's tool included, as the session's API refuses a
// room's send that has no connection.
var engine = sync.OnceValues(func() (*Server, error) { return New(nil, nil, post.Preparer{}, true) })

// RunInEngine runs a call of a Dyna tool, named mcp__dyna__<tool>, from a harness outside the box of the session in room,
// with the same decode and checks as its box. A call that reads the box's files or drives its desktop runs through
// workspace, in the session's box, as it came: a post or Discord send with paths or html, a skill or image save, visual
// and computer. Every other call goes through forward, the session's API.
func RunInEngine(ctx context.Context, req contract.ToolRequest, room contract.RoomID, forward Forward, workspace func(context.Context) contract.ToolResult) contract.ToolResult {
	s, err := engine()
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	return s.toolCall(ctx, route{forward: forward, preparer: post.Preparer{Room: room}, workspace: func(ctx context.Context) Result {
		return fromToolResult(workspace(ctx))
	}}, req)
}

func (s *Server) toolCall(ctx context.Context, r route, req contract.ToolRequest) contract.ToolResult {
	name, ok := strings.CutPrefix(req.Tool, "mcp__dyna__")
	if !ok {
		return contract.ToolResult{Error: "Unknown tool. Valid tools: " + s.names}
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(req.Args, &args); err != nil || args == nil {
		return contract.ToolResult{Error: "the arguments of a Dyna tool are an object"}
	}
	delete(args, contract.ToolInvocationArgument)
	delete(args, contract.ToolCallIDArgument)
	if req.Root != "" {
		args[contract.ToolCallIDArgument] = marshal(req.Root)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out := s.callVerb(ctx, r, callParams{Name: name, Arguments: args}, nil)
	result := contract.ToolResult{IsError: out.IsError, Structured: out.StructuredContent}
	for _, block := range out.Content {
		result.Content = append(result.Content, contract.ToolContent(block))
	}
	return result
}

// fromToolResult is a tool result as MCP's. A call that failed with no result is an error result saying why.
func fromToolResult(result contract.ToolResult) Result {
	if result.Error != "" {
		return Result{Content: []Content{{Type: "text", Text: result.Error}}, IsError: true}
	}
	out := Result{IsError: result.IsError, StructuredContent: result.Structured}
	for _, block := range result.Content {
		out.Content = append(out.Content, Content(block))
	}
	return out
}

// callTimeout bounds one call. Longer work returns an operation at once and wakes the session when it ran.
const callTimeout = mcphttp.DefaultCallTimeout

func marshal[T any](v T) json.RawMessage { data, _ := json.Marshal(v); return data }

func failed(problem contract.Error) Result {
	detail := marshal(problem)
	return Result{Content: []Content{{Type: "text", Text: string(detail)}}, IsError: true, StructuredContent: detail}
}

func failure(code contract.ErrorCode, message string) Result {
	return failed(contract.Error{Code: code, Message: message})
}

// decodeProblem words the strict decoder's refusal of an unknown field with the fields the action takes.
func decodeProblem(err error, name string, a action) string {
	field, unknown := strings.CutPrefix(err.Error(), "json: unknown field ")
	if !unknown {
		return err.Error()
	}
	fields := slices.Sorted(maps.Keys(requestProperties(a)))
	if len(fields) == 0 {
		return fmt.Sprintf("unknown field %s; %s takes no fields", field, name)
	}
	return fmt.Sprintf("unknown field %s; %s takes: %s", field, name, strings.Join(fields, ", "))
}

func (s *Server) call(ctx context.Context, p callParams) Result {
	return s.callVerb(ctx, s.route, p, nil)
}

// callVerb is call on route r, and says the action it ran, or the one it was asked for if it refused, through verb.
func (s *Server) callVerb(ctx context.Context, r route, p callParams, verb *string) Result {
	if verb == nil {
		verb = new(string)
	}
	verbs, ok := s.actions[p.Name]
	if !ok {
		return failure(contract.ErrUnknownAction, "Unknown tool. Valid tools: "+s.names)
	}
	names := make([]string, 0, len(verbs))
	for name := range verbs {
		names = append(names, name)
	}
	sort.Strings(names)
	if raw := p.Arguments["action"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, verb); err != nil {
			return failure(contract.ErrInvalid, "action is a string. Valid actions: "+strings.Join(names, ", "))
		}
	}
	if *verb == "" {
		if len(names) > 1 {
			return failure(contract.ErrInvalid, "action is required. Valid actions: "+strings.Join(names, ", "))
		}
		*verb = names[0]
	}
	if _, real := verbs[agyHelp]; p.compact && *verb == agyHelp && !real {
		if s.OnHelp != nil {
			s.OnHelp(p.Name)
		}
		return s.helpResult(p.Name)
	}
	if s.remote != nil {
		// The harness that set the reserved arguments ran this call; agy sets none, and each of its calls is its own.
		var call, root string
		if !p.compact {
			_ = json.Unmarshal(p.Arguments[contract.ToolInvocationArgument], &call)
			_ = json.Unmarshal(p.Arguments[contract.ToolCallIDArgument], &root)
		}
		if call == "" {
			call = "mcp_" + rand.Text()
		}
		delete(p.Arguments, contract.ToolInvocationArgument)
		delete(p.Arguments, contract.ToolCallIDArgument)
		p.Arguments["action"] = marshal(*verb)
		return fromToolResult(s.remote(ctx, contract.ToolRequest{Call: call, Root: root, Tool: "mcp__dyna__" + p.Name, Args: marshal(p.Arguments)}))
	}
	a, ok := verbs[*verb]
	if !ok {
		return failure(contract.ErrUnknownAction, "Unknown action. Valid actions: "+strings.Join(names, ", "))
	}
	delete(p.Arguments, "action")
	var callID string
	if raw := p.Arguments[contract.ToolCallIDArgument]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &callID); err != nil || len(callID) > 4096 {
			return failure(contract.ErrInvalid, "invalid tool call ID")
		}
		delete(p.Arguments, contract.ToolCallIDArgument)
	}
	delete(p.Arguments, contract.ToolInvocationArgument)
	var clientID json.RawMessage
	if a.op != "" {
		clientID = p.Arguments["clientId"]
		delete(p.Arguments, "clientId")
	}
	data, err := json.Marshal(p.Arguments)
	if err != nil {
		return failure(contract.ErrInvalid, err.Error())
	}
	decoded := reflect.New(a.request).Interface()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(decoded); err != nil {
		name := p.Name
		if len(names) > 1 {
			name += " " + *verb
		}
		return failure(contract.ErrInvalid, decodeProblem(err, name, a))
	}
	// In the engine, a call that reads the box's files or drives its desktop runs in the box, as it came.
	if r.workspace != nil {
		inBox := a.local != tools.NoBoxHandler || a.method == contract.MethodSkillSave || a.method == contract.MethodImageSave
		switch a.method {
		case contract.MethodPost:
			input := decoded.(*tools.PostInput)
			inBox = len(input.Paths) > 0 || input.HTML != ""
		case contract.MethodDiscordSend:
			inBox = len(decoded.(*contract.DiscordSendRequest).Paths) > 0
		}
		if inBox {
			return r.workspace(ctx)
		}
	}
	if a.method == contract.MethodDiscordSend {
		input := decoded.(*contract.DiscordSendRequest)
		if len(input.Paths) > 10 {
			return failure(contract.ErrInvalid, "at most 10 files")
		}
		for _, path := range input.Paths {
			if r.preparer.Upload == nil {
				return failure(contract.ErrUnavailable, "file upload unavailable")
			}
			file, err := r.preparer.Upload(ctx, r.preparer.Path(path))
			if err != nil {
				return failure(contract.ErrInvalid, err.Error())
			}
			input.Attachments = append(input.Attachments, file)
		}
		input.Paths = nil
		data = marshal(input)
	}
	if a.method == contract.MethodPost {
		input := decoded.(*tools.PostInput)
		if r.preparer.Upload == nil && (len(input.Paths) > 0 || input.HTML != "") {
			return failure(contract.ErrUnavailable, "Post preparation is unavailable.")
		}
		if input.Room != "" && r.preparer.Room != "" && input.Room != r.preparer.Room {
			if len(input.Paths) != 0 || input.HTML != "" {
				return failure(contract.ErrCrossRoomAttachment, "cross-room posts cannot carry attachments")
			}
			if input.EndTurn {
				return failure(contract.ErrForbidden, "cross-room posts cannot end a turn")
			}
		}
		req, checks, err := r.preparer.Prepare(ctx, *input)
		if err != nil {
			return failure(contract.ErrInvalid, err.Error())
		}
		req.ToolCallID = callID
		out, problem := r.forward(ctx, a.method, marshal(req))
		if problem != nil {
			return failed(*problem)
		}
		var response contract.PostResponse
		if err := json.Unmarshal(out, &response); err != nil {
			return failure(contract.ErrUnavailable, "Invalid post response.")
		}
		output := marshal(struct {
			contract.PostResponse
			Checks []contract.VisualCheck `json:"checks,omitempty"`
		}{response, checks})
		return Result{Content: []Content{{Type: "text", Text: string(output)}}, StructuredContent: output}
	}

	if a.method == contract.MethodSkillSave {
		in := decoded.(*tools.SkillSaveInput)
		req, err := skills.Request(in.Path, r.preparer.Dir, in.Room, in.Global)
		if err != nil {
			return failure(contract.ErrInvalid, err.Error())
		}
		req.RootOnly, req.Hosts = in.RootOnly, in.Hosts
		data = marshal(req)
	}

	if a.method == contract.MethodServiceSend {
		in := decoded.(*tools.ServiceSendInput)
		data = marshal(contract.ServiceSendRequest{Room: in.Room, Service: in.Service, To: in.To, Text: in.Text, ToolCallID: callID})
	}

	if a.method == contract.MethodImageSave {
		in := decoded.(*tools.ImageSaveInput)
		archive, err := skills.PackFolder(in.Path, r.preparer.Dir)
		if err != nil {
			return failure(contract.ErrInvalid, err.Error())
		}
		data = marshal(contract.ImageSaveRequest{Name: in.Name, Archive: archive, Room: in.Room})
	}

	if a.local == tools.VisualCheck {
		in := decoded.(*tools.FileRequest)
		in.File = r.preparer.Path(in.File)
		data = marshal(in)
	}

	if a.local != tools.NoBoxHandler {
		if r.local == nil {
			return failure(contract.ErrUnavailable, "Box tool is unavailable.")
		}
		out, problem := r.local(ctx, a.local, data)
		if problem != nil {
			return failed(*problem)
		}
		return out
	}
	if a.op != "" {
		type op struct {
			Kind contract.OpKind `json:"kind"`
			Room contract.RoomID `json:"room"`
			Args json.RawMessage `json:"args"`
		}
		type submit struct {
			Operation op              `json:"operation"`
			ClientID  json.RawMessage `json:"clientId,omitempty"`
		}
		data = marshal(submit{Operation: op{Kind: a.op, Args: data}, ClientID: clientID})
	}
	out, problem := r.forward(ctx, a.method, data)
	if problem != nil {
		return failed(*problem)
	}
	return Result{Content: []Content{{Type: "text", Text: string(out)}}, StructuredContent: out}
}

// ServeHTTP serves the full listing, which Pi reads.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, surface{tools: s.list, instructions: s.Description()})
}

// Agy serves the compact listing for agy; its calls run the same code as ServeHTTP's.
func (s *Server) Agy() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, s.agy) })
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, surf surface) {
	s.transport.Serve(w, r, mcphttp.Endpoint{
		Name:         "dyna",
		Version:      "1",
		Instructions: surf.instructions,
		Tools:        surf.tools,
		Timeout:      callTimeout,
		ParseCall: func(params json.RawMessage) (func(context.Context) Result, bool) {
			var p callParams
			if err := json.Unmarshal(params, &p); err != nil || p.Arguments == nil {
				return nil, false
			}
			return func(ctx context.Context) Result {
				var verb string
				p.compact = surf.compact
				out := s.callVerb(ctx, s.route, p, &verb)
				if p.Name == "goal" && verb == "done" && !out.IsError {
					var done contract.GoalDoneResponse
					if json.Unmarshal(out.StructuredContent, &done) == nil && done.CompletedTurn != "" {
						s.completed.Store(&done.CompletedTurn)
					}
				}
				if surf.compact && out.IsError {
					out = s.withHelp(out, p.Name, verb)
				}
				return out
			}, true
		},
		CancelResult: func(err error) Result {
			return failure(contract.ErrUnavailable, err.Error())
		},
	})
}
