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
	"path"
	"path/filepath"
	"slices"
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
	ghDir, err := c.GHSocket(ctx, dir, contract.GHReadPath)
	if err != nil {
		return "", fmt.Errorf("the agent's gh socket did not start: %w", err)
	}
	return "export DYNA_SOCKET=" + shellQuote(socket) + " DYNA_CLI_SCOPE=agent GH_CONFIG_DIR=" + shellQuote(ghDir) + ` PATH=` + shellQuote(shims) + `:"$PATH"`, nil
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
	return path, serveSocket(ctx, path, c.agentSocketHandler(id))
}

func serveSocket(ctx context.Context, path string, handler http.Handler) error {
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx }}
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	return nil
}

// GHSocket creates a private config and listener for the lifetime of this shell scope.
// The placeholder satisfies gh's login check. Only the engine has a GitHub credential.
func (c *Client) GHSocket(ctx context.Context, root, prefix string) (string, error) {
	dir, err := os.MkdirTemp(root, "gh-")
	if err != nil {
		return "", err
	}
	socket := filepath.Join(dir, "s")
	config := fmt.Sprintf("http_unix_socket: %q\nprompt: disabled\n", socket)
	if err = os.WriteFile(filepath.Join(dir, "config.yml"), []byte(config), 0600); err == nil {
		err = os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte("github.com:\n  oauth_token: dyna-placeholder\n"), 0600)
	}
	target := &url.URL{Scheme: "http", Host: "dyna", Path: prefix}
	proxy := &httputil.ReverseProxy{Transport: c.http.Transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Header.Del("Authorization")
		r.Out.Header.Del("Cookie")
	}}
	if err == nil {
		err = serveSocket(ctx, socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Don't let the engine mux clean a path out of this socket's prefix.
			if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path || !strings.HasPrefix(r.URL.Path, "/") {
				http.Error(w, "expected a canonical GitHub API path", http.StatusForbidden)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	context.AfterFunc(ctx, func() { os.RemoveAll(dir) })
	return dir, nil
}

// agentReads says a workflow agent may call the method to read.
func agentReads(method contract.Method) bool {
	rule, ok := tools.MethodRule(method)
	return ok && rule.Access == tools.UserAccess && rule.Scope == contract.ScopeRead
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
		if contract.Method(method) == contract.MethodContextPrompt {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "context show preamble and skills are only available to the main session, not workflow agents"})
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
		if r.URL.Path == contract.MCPInvokePath || r.URL.Path == contract.MCPReadPath || r.URL.Path == contract.MCPCatalogPath {
			r.Body = io.NopCloser(bytes.NewReader(body))
			c.handleBoxMCP(w, r, refuse, contract.MCPAuthorizeRequest{
				Workspace: c.workspace,
				Agent:     id,
			})
			return
		}
		if contract.Method(method) == contract.MethodPost {
			var req contract.PostRequest
			if err := json.Unmarshal(body, &req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			if len(req.Mentions) > 0 || req.Home.Kind != "" || req.ReplyTo != "" || req.Forward != "" {
				refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "a workflow agent posts only to its parent: give text and files, and no mentions, home, reply or forward"})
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
		if !agentReads(contract.Method(method)) {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: agentSocketRefusal})
			return
		}
		data, problem := c.forward(r.Context(), contract.Method(method), body)
		if problem != nil {
			refuse(w, http.StatusBadRequest, problem)
			return
		}
		// Read calls otherwise inherit the parent session's audience. A workflow
		// agent must not see root-only server URLs or command lines in a list.
		if contract.Method(method) == contract.MethodMCPList {
			var list contract.AddonListResponse
			if err := json.Unmarshal(data, &list); err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			list.Items = slices.DeleteFunc(list.Items, func(item contract.Addon) bool { return item.RootOnly })
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
