package compute

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/mcpfs"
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
	URL      string
	Headers  map[string]string
	Command  string
	Args     []string
	RootOnly bool
	Binding  string
}

func (a MCPServer) equal(b MCPServer) bool {
	return a.URL == b.URL && a.Command == b.Command && a.RootOnly == b.RootOnly && a.Binding == b.Binding &&
		slices.Equal(a.Args, b.Args) && maps.Equal(a.Headers, b.Headers)
}

func (a MCPServer) clone() MCPServer {
	return MCPServer{
		URL:      a.URL,
		Headers:  maps.Clone(a.Headers),
		Command:  a.Command,
		Args:     slices.Clone(a.Args),
		RootOnly: a.RootOnly,
		Binding:  a.Binding,
	}
}

// SetMCP replaces the box's authorized room MCP server definitions live without restarting the box.
// Unchanged servers keep their live sessions; removed or reconfigured servers are closed promptly.
func (s *Server) SetMCP(next map[string]MCPServer) {
	cloned := make(map[string]MCPServer, len(next))
	for name, cfg := range next {
		cloned[name] = cfg.clone()
	}
	var closeUpstreams []*upstream
	s.mu.Lock()
	for name, prev := range s.MCP {
		cur, ok := cloned[name]
		if !ok || !prev.equal(cur) {
			if u := s.upstreams[name]; u != nil {
				closeUpstreams = append(closeUpstreams, u)
				delete(s.upstreams, name)
			}
		}
	}
	s.MCP = cloned
	s.mu.Unlock()
	for _, u := range closeUpstreams {
		u.close()
	}
}

// CloseMCP closes all active box-local MCP upstream sessions.
func (s *Server) CloseMCP() {
	s.mu.Lock()
	var closeUpstreams []*upstream
	for name, u := range s.upstreams {
		closeUpstreams = append(closeUpstreams, u)
		delete(s.upstreams, name)
	}
	s.mu.Unlock()
	for _, u := range closeUpstreams {
		u.close()
	}
}

func (s *Server) getMCP(name string) (MCPServer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	srv, ok := s.MCP[name]
	if !ok {
		return MCPServer{}, false
	}
	return srv.clone(), true
}

func (u *upstream) close() {
	u.mu.Lock()
	u.closed = true
	cancel := u.cancel
	session := u.session
	u.session = nil
	u.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if session != nil {
		_ = session.Close()
	}
}

// upstream is the box's one session with a room MCP server, which every runtime call to it shares: started by the first
// call, and again by the next once it ended. lock is held while it starts, and a caller that stops waiting leaves.
type upstream struct {
	lock    chan struct{}
	mu      sync.Mutex
	closed  bool
	cancel  context.CancelFunc
	session *mcp.ClientSession
	raw     *rawRPCConn
}

// GetMCP returns a snapshot of the box's current authorized config for name.
func (s *Server) GetMCP(name string) (MCPServer, bool) { return s.getMCP(name) }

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
	session, _, err := s.upstreamBound(ctx, box, call.Server, false, true, call.Binding)
	if err != nil {
		if errors.Is(err, errMCPStale) {
			return nil, &contract.Error{Code: contract.ErrStale, Message: fmt.Sprintf("MCP server %s binding is stale; retry after refresh", call.Server)}
		}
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

var (
	errMCPForbidden = errors.New("MCP server is root-only and unavailable in this scope")
	errMCPStale     = errors.New("MCP server binding is stale; retry after refresh")
)

// upstream is the box's session with the room server named, started now when it has none.
func (s *Server) upstream(ctx, box context.Context, name string) (*mcp.ClientSession, error) {
	session, _, err := s.upstreamBound(ctx, box, name, false, true, "")
	return session, err
}

// upstreamBound atomically verifies server presence, optional RootOnly policy, and expectedBinding
// under s.mu while acquiring the server's exact *upstream incarnation so a concurrent SetMCP
// replacement can never execute against a different server instance.
func (s *Server) upstreamBound(ctx, box context.Context, name string, checkScope, allowRootOnly bool, expectedBinding string) (*mcp.ClientSession, *rawRPCConn, error) {
	s.mu.Lock()
	server, ok := s.MCP[name]
	if !ok {
		s.mu.Unlock()
		return nil, nil, os.ErrNotExist
	}
	if checkScope && server.RootOnly && !allowRootOnly {
		s.mu.Unlock()
		return nil, nil, errMCPForbidden
	}
	if expectedBinding != "" && server.Binding != expectedBinding {
		s.mu.Unlock()
		return nil, nil, errMCPStale
	}
	server = server.clone()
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
		return nil, nil, ctx.Err()
	}
	defer func() { <-u.lock }()
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return nil, nil, errMCPStale
	}
	if u.session != nil {
		session, raw := u.session, u.raw
		u.mu.Unlock()
		return session, raw, nil
	}
	upCtx, upCancel := context.WithCancel(box)
	u.cancel = upCancel
	u.mu.Unlock()
	clearCancel := func() {
		upCancel()
		u.mu.Lock()
		if u.cancel != nil {
			u.cancel = nil
		}
		u.mu.Unlock()
	}
	// No server-sent stream: the gateway passes on no message the server starts.
	var baseTransport mcp.Transport = &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: &http.Client{Transport: headers(server.Headers)}, DisableStandaloneSSE: true}
	if server.Command != "" {
		command := exec.CommandContext(upCtx, server.Command, server.Args...)
		command.Dir = s.Dir
		baseTransport = &mcp.CommandTransport{Command: command}
	}
	wrapped := &rawRPCTransport{inner: baseTransport}
	start, cancel := context.WithTimeout(ctx, mcpWait)
	defer cancel()
	stopOnClose := context.AfterFunc(upCtx, cancel)
	defer stopOnClose()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "dyna"}, nil).Connect(start, wrapped, nil)
	if err != nil {
		clearCancel()
		return nil, nil, err
	}
	raw := wrapped.conn
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		_ = session.Close()
		clearCancel()
		return nil, nil, errMCPStale
	}
	u.session = session
	u.raw = raw
	u.mu.Unlock()
	go func() {
		_ = session.Wait()
		u.mu.Lock()
		if u.session == session {
			u.session = nil
			u.raw = nil
			u.cancel = nil
		}
		u.mu.Unlock()
		upCancel()
	}()
	return session, raw, nil
}

type rawRPCTransport struct {
	inner mcp.Transport
	conn  *rawRPCConn
}

func (t *rawRPCTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	rc := &rawRPCConn{
		Connection: c,
		waiters:    map[string]chan *jsonrpc.Response{},
		closed:     make(chan struct{}),
	}
	t.conn = rc
	return rc, nil
}

type rawRPCConn struct {
	mcp.Connection
	seq     atomic.Uint64
	mu      sync.Mutex
	waiters map[string]chan *jsonrpc.Response
	closed  chan struct{}
	once    sync.Once
}

func (c *rawRPCConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Connection.Close()
}

func (c *rawRPCConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if err != nil {
			c.once.Do(func() { close(c.closed) })
			return nil, err
		}
		if resp, ok := msg.(*jsonrpc.Response); ok {
			if rawID, ok := resp.ID.Raw().(string); ok && strings.HasPrefix(rawID, "dyna-ext-") {
				c.mu.Lock()
				ch := c.waiters[rawID]
				delete(c.waiters, rawID)
				c.mu.Unlock()
				if ch != nil {
					ch <- resp
				}
				continue
			}
		}
		return msg, nil
	}
}

func (c *rawRPCConn) CallRaw(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c == nil {
		return nil, errors.New("raw RPC connection unavailable")
	}
	idStr := fmt.Sprintf("dyna-ext-%d", c.seq.Add(1))
	id, err := jsonrpc.MakeID(idStr)
	if err != nil {
		return nil, err
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	ch := make(chan *jsonrpc.Response, 1)
	c.mu.Lock()
	c.waiters[idStr] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiters, idStr)
		c.mu.Unlock()
	}()
	if err := c.Connection.Write(ctx, &jsonrpc.Request{ID: id, Method: method, Params: rawParams}); err != nil {
		return nil, err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-c.closed:
		return nil, errors.New("MCP connection closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const maxDiscoveryPages = 64
const maxDirectoryDepth = 8

// DiscoverServer queries one box-local room MCP server for its tools, resources, and skills
// (including MCP Skills extension skills/list and resources/directory/read) and projects them
// into a URI-deduplicated mcpfs.Server catalog snapshot.
func (s *Server) DiscoverServer(ctx, box context.Context, name, binding string) (mcpfs.Server, error) {
	session, raw, err := s.upstreamBound(ctx, box, name, false, true, binding)
	if err != nil {
		return mcpfs.Server{}, err
	}
	out := mcpfs.Server{Binding: binding, Name: name}
	initRes := session.InitializeResult()

	if initRes == nil || initRes.Capabilities == nil || initRes.Capabilities.Tools != nil {
		var cursor string
		for range maxDiscoveryPages {
			res, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
			if err != nil {
				var refused *jsonrpc.Error
				if errors.As(err, &refused) && refused.Code == jsonrpc.CodeMethodNotFound {
					break
				}
				return mcpfs.Server{}, err
			}
			for _, t := range res.Tools {
				var inSchema, outSchema json.RawMessage
				if t.InputSchema != nil {
					if data, merr := json.Marshal(t.InputSchema); merr == nil {
						inSchema = data
					}
				}
				if t.OutputSchema != nil {
					if data, merr := json.Marshal(t.OutputSchema); merr == nil {
						outSchema = data
					}
				}
				out.Tools = append(out.Tools, mcpfs.Tool{
					Name:         t.Name,
					Description:  t.Description,
					InputSchema:  inSchema,
					OutputSchema: outSchema,
				})
			}
			if res.NextCursor == "" || res.NextCursor == cursor {
				break
			}
			cursor = res.NextCursor
		}
	}

	byURI := map[string]int{}
	addResource := func(item mcpfs.Resource) {
		if item.URI == "" {
			return
		}
		if idx, exists := byURI[item.URI]; exists {
			cur := out.Resources[idx]
			if item.Name != "" && cur.Name == "" {
				cur.Name = item.Name
			}
			if item.Description != "" && cur.Description == "" {
				cur.Description = item.Description
			}
			if item.Size > 0 && cur.Size == 0 {
				cur.Size = item.Size
			}
			if item.MIMEType != "" && cur.MIMEType == "" {
				cur.MIMEType = item.MIMEType
			}
			if item.Skill {
				cur.Skill = true
			}
			if item.SkillName != "" {
				cur.SkillName = item.SkillName
			}
			if item.SkillDescription != "" {
				cur.SkillDescription = item.SkillDescription
			}
			out.Resources[idx] = cur
			return
		}
		byURI[item.URI] = len(out.Resources)
		out.Resources = append(out.Resources, item)
	}

	if initRes == nil || initRes.Capabilities == nil || initRes.Capabilities.Resources != nil {
		var cursor string
		for range maxDiscoveryPages {
			res, err := session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
			if err != nil {
				var refused *jsonrpc.Error
				if errors.As(err, &refused) && refused.Code == jsonrpc.CodeMethodNotFound {
					break
				}
				return mcpfs.Server{}, err
			}
			for _, r := range res.Resources {
				item := mcpfs.Resource{
					URI:         r.URI,
					Name:        r.Name,
					Description: r.Description,
					MIMEType:    r.MIMEType,
				}
				if r.Size > 0 {
					item.Size = uint64(r.Size)
				}
				if strings.HasPrefix(r.URI, "skill://") {
					item.Skill = true
				}
				extractSkillMeta(r.Meta, &item)
				addResource(item)
			}
			if res.NextCursor == "" || res.NextCursor == cursor {
				break
			}
			cursor = res.NextCursor
		}
	}

	// Extension discovery: paginated skills/list and dynamic resources/directory/read.
	// On HTTP servers, probe on a short-lived dedicated session so strict servers returning
	// HTTP 400/404 for unknown extension methods never poison the live StreamableHTTP session.
	if srv, ok := s.getMCP(name); ok && srv.URL != "" {
		if probeSess, probeRaw, perr := s.dialHTTPProbe(ctx, srv); perr == nil {
			discoverExtensionSkills(ctx, probeRaw, addResource)
			_ = probeSess.Close()
		}
	} else if raw != nil {
		discoverExtensionSkills(ctx, raw, addResource)
	}
	return out, nil
}

func (s *Server) dialHTTPProbe(ctx context.Context, srv MCPServer) (*mcp.ClientSession, *rawRPCConn, error) {
	httpClient := &http.Client{Transport: headers(srv.Headers)}
	rt := &rawRPCTransport{inner: &mcp.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: httpClient, DisableStandaloneSSE: true}}
	client := mcp.NewClient(&mcp.Implementation{Name: "dyna-probe", Version: "1"}, nil)
	sess, err := client.Connect(ctx, rt, nil)
	if err != nil {
		return nil, nil, err
	}
	return sess, rt.conn, nil
}

type extSkillEntry struct {
	URI         string            `json:"uri"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Resources   []extResourceItem `json:"resources"`
	Files       []extResourceItem `json:"files"`
}

type extResourceItem struct {
	URI         string `json:"uri"`
	Path        string `json:"path"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
	Size        uint64 `json:"size"`
	IsDirectory bool   `json:"isDirectory"`
	Type        string `json:"type"`
}

func discoverExtensionSkills(ctx context.Context, raw *rawRPCConn, add func(mcpfs.Resource)) {
	var cursor string
	visitedDirs := map[string]bool{}
	var walkDir func(uri, skillName, skillDesc string, depth int)
	walkDir = func(uri, skillName, skillDesc string, depth int) {
		if uri == "" || depth > maxDirectoryDepth || visitedDirs[uri] {
			return
		}
		visitedDirs[uri] = true
		var dirCursor string
		for range maxDiscoveryPages {
			params := map[string]any{"uri": uri}
			if dirCursor != "" {
				params["cursor"] = dirCursor
			}
			result, err := raw.CallRaw(ctx, "resources/directory/read", params)
			if err != nil {
				return
			}
			var page struct {
				Resources  []extResourceItem `json:"resources"`
				Entries    []extResourceItem `json:"entries"`
				NextCursor string            `json:"nextCursor"`
			}
			if json.Unmarshal(result, &page) != nil {
				return
			}
			items := append(page.Resources, page.Entries...)
			for _, entry := range items {
				childURI := entry.URI
				if childURI == "" && entry.Path != "" {
					childURI = strings.TrimRight(uri, "/") + "/" + strings.TrimLeft(entry.Path, "/")
				}
				if childURI == "" {
					continue
				}
				if entry.IsDirectory || entry.Type == "directory" || entry.MIMEType == "inode/directory" {
					walkDir(childURI, skillName, skillDesc, depth+1)
					continue
				}
				add(mcpfs.Resource{
					URI:              childURI,
					Name:             entry.Name,
					Description:      entry.Description,
					Size:             entry.Size,
					MIMEType:         entry.MIMEType,
					Skill:            true,
					SkillName:        skillName,
					SkillDescription: skillDesc,
				})
			}
			if page.NextCursor == "" || page.NextCursor == dirCursor {
				break
			}
			dirCursor = page.NextCursor
		}
	}

	for range maxDiscoveryPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := raw.CallRaw(ctx, "skills/list", params)
		if err != nil {
			return
		}
		var page struct {
			Skills     []extSkillEntry `json:"skills"`
			NextCursor string          `json:"nextCursor"`
		}
		if json.Unmarshal(result, &page) != nil {
			return
		}
		for _, sk := range page.Skills {
			listed := append(sk.Resources, sk.Files...)
			if len(listed) > 0 {
				for _, f := range listed {
					fURI := f.URI
					if fURI == "" && f.Path != "" && sk.URI != "" {
						fURI = strings.TrimRight(sk.URI, "/") + "/" + strings.TrimLeft(f.Path, "/")
					}
					if fURI == "" {
						continue
					}
					if f.IsDirectory || f.Type == "directory" || f.MIMEType == "inode/directory" {
						walkDir(fURI, sk.Name, sk.Description, 1)
						continue
					}
					add(mcpfs.Resource{
						URI:              fURI,
						Name:             f.Name,
						Description:      f.Description,
						Size:             f.Size,
						MIMEType:         f.MIMEType,
						Skill:            true,
						SkillName:        sk.Name,
						SkillDescription: sk.Description,
					})
				}
			} else if sk.URI != "" {
				if strings.HasSuffix(sk.URI, "/SKILL.md") {
					add(mcpfs.Resource{
						URI:              sk.URI,
						Name:             "SKILL.md",
						Description:      sk.Description,
						Skill:            true,
						SkillName:        sk.Name,
						SkillDescription: sk.Description,
					})
				} else {
					// Dynamic skill root (e.g. skill://live/refs/today) enumerated via resources/directory/read.
					walkDir(sk.URI, sk.Name, sk.Description, 1)
				}
			}
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
}

func extractSkillMeta(meta mcp.Meta, item *mcpfs.Resource) {
	if len(meta) == 0 {
		return
	}
	for _, key := range []string{"skill", "mcpfs/skill", "openai/skill"} {
		raw, ok := meta[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case bool:
			if v {
				item.Skill = true
			}
		case map[string]any:
			item.Skill = true
			if name, ok := v["name"].(string); ok && name != "" {
				item.SkillName = name
			}
			if desc, ok := v["description"].(string); ok && desc != "" {
				item.SkillDescription = desc
			}
		}
	}
}

// CallTool executes one tool on an authorized box-local room MCP server for `dyna mcp invoke`.
// When expectedBinding is non-empty, it rejects execution if the local server's binding no longer matches.
func (s *Server) CallTool(ctx, box context.Context, serverName, toolName string, rawArgs json.RawMessage, allowRootOnly bool, expectedBinding string) (contract.MCPInvokeResponse, *contract.Error) {
	if serverName == "" || toolName == "" {
		return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "server and tool are required"}
	}
	var parsedArgs any = map[string]any{}
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawArgs))
		dec.UseNumber()
		if err := dec.Decode(&parsedArgs); err != nil {
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid tool arguments JSON: " + err.Error()}
		}
	}
	session, raw, err := s.upstreamBound(ctx, box, serverName, true, allowRootOnly, expectedBinding)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("MCP server %s is not available in this scope", serverName)}
		case errors.Is(err, errMCPForbidden):
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("MCP server %s is root-only and unavailable in this scope", serverName)}
		case errors.Is(err, errMCPStale):
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrStale, Message: fmt.Sprintf("MCP server %s binding is stale; retry after refresh", serverName)}
		default:
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("MCP server %s did not start: %v", serverName, err)}
		}
	}
	if raw != nil {
		rawRes, callErr := raw.CallRaw(ctx, "tools/call", map[string]any{
			"name":      toolName,
			"arguments": parsedArgs,
		})
		if callErr != nil {
			msg := callErr.Error()
			if len(msg) > mcpProblemBytes {
				msg = "the MCP tool call failed with a diagnostic too large to show, so its outcome is unknown"
			}
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: msg}
		}
		if len(rawRes) > mcpAnswerBytes {
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("the MCP answer is larger than %d bytes", mcpAnswerBytes)}
		}
		var meta struct {
			IsError bool `json:"isError"`
		}
		_ = json.Unmarshal(rawRes, &meta)
		return contract.MCPInvokeResponse{Result: rawRes, IsError: meta.IsError}, nil
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: parsedArgs})
	if err != nil {
		msg := err.Error()
		if len(msg) > mcpProblemBytes {
			msg = "the MCP tool call failed with a diagnostic too large to show, so its outcome is unknown"
		}
		return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: msg}
	}
	data, err := json.Marshal(res)
	if err != nil {
		return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
	}
	if len(data) > mcpAnswerBytes {
		return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("the MCP answer is larger than %d bytes", mcpAnswerBytes)}
	}
	return contract.MCPInvokeResponse{Result: data, IsError: res.IsError}, nil
}

// ReadResource lazily reads one authorized resource URI from a box-local room MCP server.
// Single text/blob replies return raw UTF-8/decoded bytes; multipart replies (>1 content block)
// return a JSON array preserving the individual content blocks (matching openai/mcpfs).
func (s *Server) ReadResource(ctx, box context.Context, serverName, uri string, allowRootOnly bool, expectedBinding string) ([]byte, error) {
	session, raw, err := s.upstreamBound(ctx, box, serverName, true, allowRootOnly, expectedBinding)
	if err != nil {
		if errors.Is(err, errMCPForbidden) {
			return nil, os.ErrPermission
		}
		return nil, err
	}
	if raw != nil {
		rawRes, callErr := raw.CallRaw(ctx, "resources/read", map[string]any{"uri": uri})
		if callErr != nil {
			return nil, callErr
		}
		var envelope struct {
			Contents []json.RawMessage `json:"contents"`
		}
		if err := json.Unmarshal(rawRes, &envelope); err != nil {
			return nil, err
		}
		switch len(envelope.Contents) {
		case 0:
			return nil, nil
		case 1:
			var item struct {
				Text string  `json:"text"`
				Blob *string `json:"blob"`
			}
			if err := json.Unmarshal(envelope.Contents[0], &item); err != nil {
				return nil, err
			}
			if item.Blob != nil {
				decoded, err := base64.StdEncoding.DecodeString(*item.Blob)
				if err != nil {
					return nil, err
				}
				return decoded, nil
			}
			return []byte(item.Text), nil
		default:
			var rawEnvelope struct {
				Contents json.RawMessage `json:"contents"`
			}
			if err := json.Unmarshal(rawRes, &rawEnvelope); err != nil {
				return nil, err
			}
			return rawEnvelope.Contents, nil
		}
	}
	res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	switch len(res.Contents) {
	case 0:
		return nil, nil
	case 1:
		item := res.Contents[0]
		if len(item.Blob) > 0 {
			return item.Blob, nil
		}
		return []byte(item.Text), nil
	default:
		return json.Marshal(res.Contents)
	}
}
