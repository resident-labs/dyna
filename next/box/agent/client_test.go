package agent

import (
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
