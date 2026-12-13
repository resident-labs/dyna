package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

const engineClosed = "The engine connection closed during this call, so its result is unknown."

func TestAToolCallKnowsTheEngineConnectionClosed(t *testing.T) {
	for name, err := range map[string]error{
		"EOF":            &url.Error{Op: "Post", URL: "http://dyna/v1/hostexec.run", Err: io.EOF},
		"body cut short": io.ErrUnexpectedEOF,
		"reset":          &url.Error{Op: "Post", URL: "http://dyna/v1/post", Err: &net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}},
	} {
		if got := callProblem(err); got.Code != contract.ErrUnavailable || got.Message != engineClosed {
			t.Errorf("%s: %+v", name, got)
		}
	}
	other := errors.New("dial unix: no such file or directory")
	if got := callProblem(other); got.Code != contract.ErrUnavailable || got.Message != other.Error() {
		t.Errorf("%+v", got)
	}
}

// The engine drops the socket after it read the call, as a restart does.
func TestForwardReportsASocketClosedDuringTheCall(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
	}()
	_, problem := NewClient(socket).forward(context.Background(), contract.MethodPost, []byte(`{}`))
	if problem == nil || problem.Message != engineClosed {
		t.Fatalf("%+v", problem)
	}
}

// The native ledger already contains this input when the worker reconnects.
// Its first acknowledgment loses the HTTP/2 stream after the engine reads it.
func TestReplayedDeliveryKeepsItsTurnAcrossAReset(t *testing.T) {
	var attempts atomic.Int32
	ended := make(chan struct{}, 1)
	client := newClient(conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/delivery.done":
			var req contract.DeliveryDoneRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Delivery != 42 || r.Header.Get(contract.TurnHeader) != "turn_replayed" {
				t.Errorf("delivery %+v (%v), turn %q", req, err, r.Header.Get(contract.TurnHeader))
			}
			if attempts.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
			ended <- struct{}{}
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go client.Run(ctx)
	h := &harnessFake{delivered: map[contract.DeliverySeq]bool{42: true}}
	runner := &Runner{Harness: h, Sink: client}
	start := contract.TurnStart{Turn: "turn_replayed", Inputs: []contract.TurnInput{{Delivery: 42}}}
	if err := runner.Handle(ctx, contract.BoxMessage{Body: start}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
		if attempts.Load() != 2 {
			t.Fatalf("got %d attempts", attempts.Load())
		}
	case err := <-runner.Errors():
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestAgentDispatchWaitsForTheSocketButNotForAHeldProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts int
		client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			var req contract.AgentDispatchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Workspace != "ws" || req.Turn.ID != "one" {
				t.Fatalf("changed attempt: %+v (%v)", req, err)
			}
			attempts++
			switch attempts {
			case 1:
				return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ENOENT}
			case 2:
				return nil, io.ErrUnexpectedEOF
			case 3:
				data, _ := json.Marshal(contract.AgentDispatchResponse{Conversation: contract.ConversationStart{Generation: "legacy"}})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
			case 4:
				data, _ := json.Marshal(contract.Error{Code: contract.ErrUnavailable, Message: "agent provider held"})
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(bytes.NewReader(data))}, nil
			default:
				t.Fatal("retried an engine refusal")
				return nil, io.EOF
			}
		})})
		// No outbox pump: a waiting dispatch cannot depend on it.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req := contract.AgentDispatchRequest{Workspace: "ws", Turn: contract.AgentTurn{ID: "one"}}
		start := time.Now()
		got, err := client.AgentDispatch(ctx, req)
		if err != nil || got.Conversation.Generation != "legacy" || attempts != 3 || time.Since(start) != 1500*time.Millisecond {
			t.Fatalf("dispatch after %v (%d tries): %+v %v", time.Since(start), attempts, got, err)
		}
		var refusal apiError
		if _, err := client.AgentDispatch(ctx, req); !errors.As(err, &refusal) || refusal.code != contract.ErrUnavailable || attempts != 4 {
			t.Fatalf("refusal after %d tries: %v", attempts, err)
		}
	})
}

func TestAgentControlWaitsOnlyForADial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts int
		client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
			}
			// The steer arrived. A lost response must not repeat it.
			return nil, io.EOF
		})})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := client.AgentControl(ctx, contract.AgentControlRequest{ID: "one", Text: "new input"})
		if !errors.Is(err, io.EOF) || attempts != 2 {
			t.Fatalf("control after %d tries: %v", attempts, err)
		}
	})
}
