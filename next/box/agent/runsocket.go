package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

// A workflow run's CLI socket: the dyna command in its agents' shells talks to it. It allows a post, which goes to the run's
// owner, the file uploads a post's attachments need, and the methods that only read; anything else is refused, so an agent's
// shell can do no more than its post tool and the reads.

const runSocketRefusal = "a workflow agent's dyna command can only post to its parent and read; tell your parent what you need with post"

// runSocket serves the run's socket in dir until ctx ends, and returns its path. forward sends a method call to the engine, and
// engine is the transport to the engine's socket, for uploads.
func runSocket(ctx context.Context, dir string, run contract.WorkflowRunID, forward func(context.Context, contract.Method, []byte) ([]byte, *contract.Error), engine http.RoundTripper, post func(context.Context, contract.Workflow2PostRequest) error) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	// A name of its own each time, so a replaced run's cleanup never removes the socket of the run that replaced it.
	path := filepath.Join(dir, string(run)+"-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".sock")
	_ = os.Remove(path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		return "", err
	}
	server := &http.Server{Handler: runSocketHandler(run, forward, engine, post)}
	go func() {
		<-ctx.Done()
		_ = server.Close()
		_ = os.Remove(path)
	}()
	go func() { _ = server.Serve(listener) }()
	return path, nil
}

func runSocketHandler(run contract.WorkflowRunID, forward func(context.Context, contract.Method, []byte) ([]byte, *contract.Error), engine http.RoundTripper, post func(context.Context, contract.Workflow2PostRequest) error) http.Handler {
	files := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: "dyna"}) }, Transport: engine}
	refuse := func(w http.ResponseWriter, status int, problem *contract.Error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(problem)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ok := strings.CutPrefix(r.URL.Path, "/v1/")
		if !ok || r.Method != http.MethodPost {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: runSocketRefusal})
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
		if contract.Method(method) == contract.MethodPost {
			var req contract.PostRequest
			if err := json.Unmarshal(body, &req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			if len(req.Mentions) > 0 || req.Home.Kind != "" || req.ReplyTo != "" || req.Forward != "" || req.VisualUpdate != "" || req.VisualReply != "" {
				refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "a workflow agent posts only to its parent: give text and files, and no mentions, home, reply or visual"})
				return
			}
			if err := post(r.Context(), contract.Workflow2PostRequest{Run: run, Text: req.Text, Data: req.Data, Attachments: req.Attachments}); err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(contract.PostResponse{})
			return
		}
		if rule, ok := tools.MethodRule(contract.Method(method)); !ok || rule.Access != tools.UserAccess || rule.Scope != contract.ScopeRead {
			refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: runSocketRefusal})
			return
		}
		data, problem := forward(r.Context(), contract.Method(method), body)
		if problem != nil {
			refuse(w, http.StatusBadRequest, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
