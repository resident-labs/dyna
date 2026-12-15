package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
)

// turnSignals tracks engine-verified turn completion signals observed from workspace ToolResults
// (dyna post --end-turn and dyna goal done) per turn, independent of stdout or shell environment.
type turnSignals struct {
	mu        sync.Mutex
	endPosts  map[contract.TurnID][]contract.EventID
	completed atomic.Pointer[contract.TurnID]
}

func (s *turnSignals) Record(turn contract.TurnID, endPosts []contract.EventID, taskCompleted contract.TurnID) {
	if taskCompleted != "" {
		id := taskCompleted
		s.completed.Store(&id)
	}
	if turn == "" || len(endPosts) == 0 {
		return
	}
	s.mu.Lock()
	if s.endPosts == nil {
		s.endPosts = map[contract.TurnID][]contract.EventID{}
	}
	s.endPosts[turn] = append(s.endPosts[turn], endPosts...)
	s.mu.Unlock()
}

func (s *turnSignals) RecordTaskCompleted(turn contract.TurnID) {
	if turn == "" {
		return
	}
	id := turn
	s.completed.Store(&id)
}

func (s *turnSignals) TaskCompleted(turn contract.TurnID) bool {
	id := s.completed.Load()
	return id != nil && *id == turn
}

func (s *turnSignals) TakeEndPosts(turn contract.TurnID) []contract.EventID {
	s.mu.Lock()
	defer s.mu.Unlock()
	posts := s.endPosts[turn]
	delete(s.endPosts, turn)
	return posts
}

func (s *turnSignals) Clear(turn contract.TurnID) {
	s.mu.Lock()
	delete(s.endPosts, turn)
	s.mu.Unlock()
}

// sessionShell creates a per-bash-invocation Unix socket bound to (turn, call, root) outside the shell process.
// It overwrites ToolCallID on post and service.send from the trusted root call ID (ignoring shell env),
// and records engine-verified endTurn and goal.done completion signals strictly from HTTP 200 engine responses
// received while the bash call is still in foreground.
func (c *Client) sessionShell(dir string, onTaskCompleted func(contract.TurnID)) func(contract.TurnID, string, string) (*compute.SessionCallSocket, error) {
	return func(turn contract.TurnID, call, root string) (*compute.SessionCallSocket, error) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		var id [8]byte
		_, _ = rand.Read(id[:])
		path := filepath.Join(dir, hex.EncodeToString(id[:])+".sock")
		listener, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		state := &callSignalState{turn: turn, call: call, root: root, onTaskCompleted: onTaskCompleted}
		server := &http.Server{Handler: c.sessionCallHandler(state)}
		go func() { _ = server.Serve(listener) }()
		closeOnce := sync.OnceFunc(func() {
			_ = server.Close()
			_ = os.Remove(path)
		})
		return &compute.SessionCallSocket{
			Socket: path,
			Seal:   state.seal,
			Close:  closeOnce,
		}, nil
	}
}

type callSignalState struct {
	turn            contract.TurnID
	call            string
	root            string
	onTaskCompleted func(contract.TurnID)

	mu            sync.Mutex
	sealed        bool
	endPosts      []contract.EventID
	taskCompleted contract.TurnID
}

func (s *callSignalState) isSealed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sealed
}

func (s *callSignalState) seal() ([]contract.EventID, contract.TurnID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
	return append([]contract.EventID(nil), s.endPosts...), s.taskCompleted
}

func (s *callSignalState) recordEndPost(id contract.EventID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed || id == "" {
		return
	}
	s.endPosts = append(s.endPosts, id)
}

func (s *callSignalState) recordTaskCompleted(turn contract.TurnID) {
	s.mu.Lock()
	sealed := s.sealed
	if !sealed && turn != "" {
		s.taskCompleted = turn
	}
	s.mu.Unlock()
	if !sealed && turn != "" && s.onTaskCompleted != nil {
		s.onTaskCompleted(turn)
	}
}

func (c *Client) sessionCallHandler(state *callSignalState) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: "dyna"}) },
		Transport: c.http.Transport,
	}
	refuse := func(w http.ResponseWriter, status int, problem *contract.Error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(problem)
	}
	forwardRaw := func(ctx context.Context, path string, body []byte) (int, http.Header, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna"+path, bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, outgoingLimit))
		return resp.StatusCode, resp.Header, data, err
	}
	writeRaw := func(w http.ResponseWriter, status int, hdr http.Header, data []byte) {
		for k, vals := range hdr {
			if k == "Content-Length" {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(data)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			proxy.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/v1/" + string(contract.MethodPost):
			body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			var req contract.PostRequest
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			// Always bind ToolCallID from the trusted harness root call ID, never shell environment.
			req.ToolCallID = state.root
			direct := state.root == "" || state.call == "" || state.root == state.call
			if req.EndTurn {
				if state.isSealed() {
					refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "a background job cannot end a turn"})
					return
				}
				if !direct {
					req.EndTurn = false
				}
			}
			payload, err := json.Marshal(req)
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, payload)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			if status == http.StatusOK && req.EndTurn {
				var resp contract.PostResponse
				if json.Unmarshal(data, &resp) == nil && resp.Event != "" && resp.EndedTurn != "" && resp.EndedTurn == state.turn {
					state.recordEndPost(resp.Event)
				}
			}
			writeRaw(w, status, hdr, data)
		case "/v1/" + string(contract.MethodGoalDone):
			body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, body)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			if status == http.StatusOK {
				var resp contract.GoalDoneResponse
				if json.Unmarshal(data, &resp) == nil && resp.CompletedTurn != "" && resp.CompletedTurn == state.turn {
					state.recordTaskCompleted(resp.CompletedTurn)
				}
			}
			writeRaw(w, status, hdr, data)
		case "/v1/" + string(contract.MethodServiceSend):
			body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			var req contract.ServiceSendRequest
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			req.ToolCallID = state.root
			payload, err := json.Marshal(req)
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, payload)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			writeRaw(w, status, hdr, data)
		default:
			proxy.ServeHTTP(w, r)
		}
	})
}
