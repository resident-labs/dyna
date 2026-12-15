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

// taskCompletedTracker tracks an engine-verified goal.done task completion for PiG's FinishTurnHook.
type taskCompletedTracker struct {
	completed atomic.Pointer[contract.TurnID]
}

func (s *taskCompletedTracker) Record(turn contract.TurnID) {
	if turn == "" {
		return
	}
	id := turn
	s.completed.Store(&id)
}

func (s *taskCompletedTracker) Completed(turn contract.TurnID) bool {
	id := s.completed.Load()
	return id != nil && *id == turn
}

// sessionShell creates a per-bash-invocation Unix socket bound to (turn, call, root, canEndTurn) outside the shell process.
// It overwrites ToolCallID on post and service.send from the trusted root call ID (ignoring shell env),
// refuses unsupported or sealed endTurn posts before forwarding to the engine, and waits in Seal() for any
// already-admitted foreground endTurn/goal.done request to receive its engine ACK without blocking on normal posts/jobs.
func (c *Client) sessionShell(dir string, onTaskCompleted func(contract.TurnID)) func(contract.TurnID, string, string, bool) (*compute.SessionCallSocket, error) {
	return func(turn contract.TurnID, call, root string, canEndTurn bool) (*compute.SessionCallSocket, error) {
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
		state := &callSignalState{turn: turn, call: call, root: root, canEndTurn: canEndTurn, onTaskCompleted: onTaskCompleted}
		state.cond = sync.NewCond(&state.mu)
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
	canEndTurn      bool
	onTaskCompleted func(contract.TurnID)

	mu            sync.Mutex
	cond          *sync.Cond
	sealed        bool
	inflight      int
	endPosts      []contract.EventID
	taskCompleted contract.TurnID
}

// admitEndTurn atomically checks sealed/capability and reserves an in-flight slot so Seal waits for its engine ACK.
func (s *callSignalState) admitEndTurn() (ok, sealed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return false, true
	}
	if !s.canEndTurn {
		return false, false
	}
	s.inflight++
	return true, false
}

// finishEndTurn records an engine-verified event ID for an already-admitted endTurn request (even if Seal started meanwhile)
// and releases its in-flight slot.
func (s *callSignalState) finishEndTurn(id contract.EventID) {
	s.mu.Lock()
	if id != "" {
		s.endPosts = append(s.endPosts, id)
	}
	s.inflight--
	if s.inflight == 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *callSignalState) admitGoalDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return false
	}
	s.inflight++
	return true
}

func (s *callSignalState) finishGoalDone(turn contract.TurnID) {
	s.mu.Lock()
	if turn != "" {
		s.taskCompleted = turn
	}
	s.inflight--
	if s.inflight == 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
	if turn != "" && s.onTaskCompleted != nil {
		s.onTaskCompleted(turn)
	}
}

func (s *callSignalState) seal() ([]contract.EventID, contract.TurnID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
	for s.inflight > 0 {
		s.cond.Wait()
	}
	return append([]contract.EventID(nil), s.endPosts...), s.taskCompleted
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
	forwardRaw := func(ctx context.Context, path string, body []byte, canEndTurn bool) (int, http.Header, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna"+path, bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if canEndTurn {
			req.Header.Set(contract.CanEndTurnHeader, "1")
		}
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
			admitted := false
			if req.EndTurn {
				var sealed bool
				admitted, sealed = state.admitEndTurn()
				if !admitted {
					if sealed {
						refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "a background job cannot end a turn"})
					} else {
						refuse(w, http.StatusForbidden, &contract.Error{Code: contract.ErrForbidden, Message: "post --end-turn is not supported on this harness or call; send a normal post without --end-turn"})
					}
					return
				}
			}
			var recorded contract.EventID
			if admitted {
				defer func() { state.finishEndTurn(recorded) }()
			}
			payload, err := json.Marshal(req)
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, payload, admitted)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			if admitted && status == http.StatusOK {
				var resp contract.PostResponse
				if json.Unmarshal(data, &resp) == nil && resp.Event != "" && resp.EndedTurn != "" && resp.EndedTurn == state.turn {
					recorded = resp.Event
				}
			}
			writeRaw(w, status, hdr, data)
		case "/v1/" + string(contract.MethodGoalDone):
			body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			admitted := state.admitGoalDone()
			var completed contract.TurnID
			if admitted {
				defer func() { state.finishGoalDone(completed) }()
			}
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, body, false)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			if admitted && status == http.StatusOK {
				var resp contract.GoalDoneResponse
				if json.Unmarshal(data, &resp) == nil && resp.CompletedTurn != "" && resp.CompletedTurn == state.turn {
					completed = resp.CompletedTurn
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
			status, hdr, data, err := forwardRaw(r.Context(), r.URL.Path, payload, false)
			if err != nil {
				refuse(w, http.StatusBadGateway, &contract.Error{Code: contract.ErrUnavailable, Message: err.Error()})
				return
			}
			writeRaw(w, status, hdr, data)
		case contract.MCPInvokePath:
			if c.mcpInvoke == nil {
				refuse(w, http.StatusNotFound, &contract.Error{Code: contract.ErrUnavailable, Message: "MCP tool invocation is unavailable in this box"})
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, outgoingLimit))
			if err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			var req contract.MCPInvokeRequest
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				refuse(w, http.StatusBadRequest, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()})
				return
			}
			res, problem := c.mcpInvoke(r.Context(), req.Server, req.Tool, req.Arguments, c.mcpAllowRoot)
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
		default:
			proxy.ServeHTTP(w, r)
		}
	})
}
