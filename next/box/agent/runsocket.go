package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

// A workflow agent's CLI socket allows a post to its parent, file uploads for attachments and reads.
const agentSocketRefusal = "a workflow agent's dyna command can only post to its parent and read; tell your parent what you need with post"

// agentShell gives each workflow agent's bash tool the build lock's shims and its own restricted socket.
// Without that socket the dyna command would reach the session's, so fail the turn instead.
func (c *Client) agentShell(ctx context.Context, id contract.AgentID, dir, shims string) (string, error) {
	socket, err := c.agentSocket(ctx, dir, id)
	if err != nil {
		return "", fmt.Errorf("the agent's CLI socket did not start: %w", err)
	}
	return "export DYNA_SOCKET=" + shellQuote(socket) + ` DYNA_CLI_SCOPE=agent PATH=` + shellQuote(shims) + `:"$PATH"`, nil
}

// shellQuote quotes text for sh.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// agentSocket binds the shell's posts to this turn, never an ID supplied by the command. A fresh path even
// on a restart keeps an old shell from reaching a new turn. Closing the listener unlinks its socket.
func (c *Client) agentSocket(ctx context.Context, dir string, id contract.AgentID) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, rand.Text()+".sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		return "", err
	}
	server := &http.Server{Handler: c.agentSocketHandler(id), BaseContext: func(net.Listener) context.Context { return ctx }}
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	return path, nil
}

func (c *Client) agentSocketHandler(id contract.AgentID) http.Handler {
	files := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: "dyna"}) }, Transport: c.http.Transport}
	refuse := func(w http.ResponseWriter, status int, problem *contract.Error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(problem)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ok := strings.CutPrefix(r.URL.Path, "/v1/")
		if !ok || r.Method != http.MethodPost {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: agentSocketRefusal})
			return
		}
		if method == "files" {
			files.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
		if err != nil {
			refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
			return
		}
		if r.URL.Path == contract.MCPInvokePath {
			if c.mcpInvoke == nil {
				refuse(w, http.StatusNotFound, &contract.Error{Code: contract.ErrUnavailable, Message: "MCP tool invocation is unavailable in this box"})
				return
			}
			var req contract.MCPInvokeRequest
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			// Workflow agents never get root-only room MCP servers.
			res, problem := c.mcpInvoke(r.Context(), req.Server, req.Tool, req.Arguments, false)
			if problem != nil {
				status := http.StatusBadRequest
				switch problem.Code {
				case contract.ErrForbidden:
					status = http.StatusForbidden
				case contract.ErrNotFound:
					status = http.StatusNotFound
				case contract.ErrUnavailable:
					status = http.StatusBadGateway
				}
				refuse(w, status, problem)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		if contract.Method(method) == contract.MethodPost {
			var req contract.PostRequest
			if err := json.Unmarshal(body, &req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			if len(req.Mentions) > 0 || req.Home.Kind != "" || req.ReplyTo != "" || req.Forward != "" || req.VisualUpdate != "" || req.VisualReply != "" || req.EndTurn {
				refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "a workflow agent posts only to its parent: give text and files, and no mentions, home, reply, visual or endTurn"})
				return
			}
			if err := c.AgentPost(r.Context(), contract.AgentPostRequest{ID: id, Text: req.Text, Data: req.Data, Attachments: req.Attachments}); err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(contract.PostResponse{})
			return
		}
		if rule, ok := tools.MethodRule(contract.Method(method)); !ok || rule.Access != tools.UserAccess || rule.Scope != contract.ScopeRead {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: agentSocketRefusal})
			return
		}
		data, problem := c.forward(r.Context(), contract.Method(method), body)
		if problem != nil {
			refuse(w, http.StatusBadRequest, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
