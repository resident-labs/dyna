package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// The engine restarts, then the new engine refuses the old workspace's
// channel. Run the pinned worker as the manager does: only exit zero proves
// clean terminal loss. Parking or an ordinary command failure are both wrong.
func TestPiGWorkerStaleChannelAfterRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	home := t.TempDir()
	socket := filepath.Join(home, "link")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fd, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "provider-worker")
	cmd.Dir = home
	cmd.Env = []string{"DYNA_TEST_CLI=1", "DYNA_PROVIDER_ADAPTER=" + string(contract.HarnessPig), "HOME=" + home, "PI_CODING_AGENT_DIR=" + filepath.Join(home, "pi"), "PATH=" + os.Getenv("PATH")}
	cmd.ExtraFiles = []*os.File{fd}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for _, restart := range []bool{false, true} {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		channel := make(chan struct{}, 1)
		go provider.ServeLink(ctx, conn, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case contract.RuntimeHelloPath:
				if restart {
					t.Error("worker reopened its harness on reconnect")
				}
				json.NewEncoder(w).Encode(contract.RuntimeHello{
					Session: "session", Generation: "old", Harness: contract.HarnessPig, Workdir: "/box/work",
					Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "gpt-6.3-astra", Thinking: contract.ThinkingLow},
				})
			case "/v1/box/channel":
				channel <- struct{}{}
				if restart {
					w.WriteHeader(http.StatusConflict)
					json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrConflict, Message: "the conversation or its compute workspace is no longer current"})
					return
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			default:
				t.Errorf("unexpected worker request: %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		select {
		case <-channel:
		case err := <-done:
			t.Fatalf("worker exited before channel, restart=%v: %v", restart, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !restart {
			conn.Close()
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("worker did not confirm retirement: %v", err)
	}
}

// Killing a provider-worker mid-turn with SIGKILL must not lose its native
// conversation: restarting with DYNA_RESUME=1 on the same HOME re-syncs from
// the engine's acked transcript offset, continues the interrupted turn without
// replaying the input or tool call, and keeps the same session file.
func TestWorkerSIGKILLMidTurnResumesSameConversation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	home := t.TempDir()
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	hello := contract.RuntimeHello{
		Session: "ses_kill", Generation: "gen-kill", Harness: contract.HarnessPig,
		Model:          contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		TextOnlyModels: []contract.TextOnlyModel{{Provider: contract.ModelProviderAnthropic, Model: "test-model"}},
		Instructions:   "You are a test worker.", Workdir: "/box/work/repo",
	}
	model := pigtest.NewModel(
		[]pigtest.Block{{Text: "first answer"}},
		[]pigtest.Block{{Tool: "read", Input: `{"path":"note.txt"}`}},
		[]pigtest.Block{{Text: "recovered after sigkill"}},
		[]pigtest.Block{{Text: "third answer"}},
	)
	outputs := make(chan contract.TurnOutputRequest, 4)
	toolEntered := make(chan struct{}, 1)
	var mu sync.Mutex
	var transcript []byte
	var toolCalls int
	var pending *contract.BoxMessage
	wake := make(chan struct{}, 1)
	dispatch := func(msg contract.BoxMessage) {
		mu.Lock()
		pending = &msg
		mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			json.NewEncoder(w).Encode(hello)
		case "/v1/box/channel":
			var last *contract.BoxMessage
			for {
				mu.Lock()
				msg := pending
				mu.Unlock()
				if msg != nil && msg != last {
					last = msg
					if json.NewEncoder(w).Encode(*msg) != nil || http.NewResponseController(w).Flush() != nil {
						return
					}
				}
				select {
				case <-r.Context().Done():
					return
				case <-wake:
				}
			}
		case "/v1/compute.context", "/v1/turn.activity", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		case "/v1/tool.call":
			mu.Lock()
			toolCalls++
			mu.Unlock()
			select {
			case toolEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if len(req.Bytes) > 0 && req.Offset != int64(len(transcript)) {
				t.Errorf("append from %d after %d bytes", req.Offset, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
		case "/v1/delivery.done":
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			mu.Lock()
			pending = nil
			mu.Unlock()
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
			outputs <- req
		default:
			t.Errorf("unexpected worker request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})

	socket := filepath.Join(home, "link")
	launch := func(resume bool) (*exec.Cmd, net.Conn, chan error) {
		t.Helper()
		if resume {
			_ = os.Remove(socket)
		}
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		listener.SetUnlinkOnClose(false)
		fd, err := listener.File()
		listener.Close()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "/proc/self/exe", "provider-worker")
		cmd.Dir = cwd
		cmd.Env = []string{
			"DYNA_TEST_CLI=1",
			"DYNA_PROVIDER_ADAPTER=" + string(contract.HarnessPig),
			"HOME=" + home,
			"TMPDIR=" + home,
			"PI_CODING_AGENT_DIR=" + filepath.Join(home, "pi"),
			"PATH=" + os.Getenv("PATH"),
		}
		if resume {
			cmd.Env = append(cmd.Env, "DYNA_RESUME=1")
		}
		cmd.ExtraFiles = []*os.File{fd}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			fd.Close()
			t.Fatal(err)
		}
		fd.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		go provider.ServeLink(ctx, conn, handler)
		return cmd, conn, done
	}

	// Start worker 1 and finish turn 1.
	cmd1, conn1, done1 := launch(false)
	dispatch(contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_1", Conversation: &contract.ConversationStart{Generation: hello.Generation, Recovery: "fresh worker"},
		Inputs: []contract.TurnInput{{Delivery: 1, Text: "first prompt"}}, Model: hello.Model,
	}})
	select {
	case got := <-outputs:
		if got.Turn != "turn_1" || got.Final != "first answer" || got.Outcome != contract.TurnCompleted {
			t.Fatalf("turn 1: %+v", got)
		}
	case err := <-done1:
		t.Fatalf("worker 1 exited on turn 1: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Start turn 2, wait until the tool is in flight, then SIGKILL worker 1.
	dispatch(contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_2", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 2, Text: "NEVER_REPLAY_SECOND"}}, Model: hello.Model,
	}})
	select {
	case <-toolEntered:
	case err := <-done1:
		t.Fatalf("worker 1 exited before tool: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := cmd1.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	conn1.Close()
	if err := <-done1; err == nil {
		t.Fatal("worker 1 exited cleanly after SIGKILL")
	}
	if ws, ok := cmd1.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("unexpected worker 1 exit state: %v", cmd1.ProcessState)
	}

	// Start worker 2 on the same HOME with DYNA_RESUME=1 and replay turn 2.
	cmd2, conn2, done2 := launch(true)
	defer func() {
		conn2.Close()
		_ = cmd2.Process.Signal(syscall.SIGTERM)
		<-done2
	}()
	select {
	case got := <-outputs:
		if got.Turn != "turn_2" || got.Outcome != contract.TurnCompleted || got.Final != "recovered after sigkill" {
			t.Fatalf("turn 2 after SIGKILL: %+v", got)
		}
	case err := <-done2:
		t.Fatalf("worker 2 exited on turn 2: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Turn 3 proves the exact native conversation stayed intact.
	dispatch(contract.BoxMessage{Body: contract.TurnStart{
		Turn: "turn_3", Conversation: &contract.ConversationStart{Generation: hello.Generation},
		Inputs: []contract.TurnInput{{Delivery: 3, Text: "third prompt"}}, Model: hello.Model,
	}})
	select {
	case got := <-outputs:
		if got.Turn != "turn_3" || got.Outcome != contract.TurnCompleted || got.Final != "third answer" {
			t.Fatalf("turn 3: %+v", got)
		}
	case err := <-done2:
		t.Fatalf("worker 2 exited on turn 3: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	files, err := filepath.Glob(filepath.Join(home, "sessions", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected exactly 1 native session file, got %v (%v)", files, err)
	}
	mu.Lock()
	calls := toolCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("tool ran %d times, want 1", calls)
	}
	reqs := model.Requests()
	if len(reqs) != 4 {
		t.Fatalf("model requests = %d, want 4", len(reqs))
	}
	if !strings.Contains(reqs[2].AllText(), "interrupted: the session restarted") {
		t.Fatalf("continue request missing interrupted tool result: %s", reqs[2].AllText())
	}
	if !strings.Contains(reqs[3].AllText(), "first answer") || strings.Count(reqs[3].AllText(), "NEVER_REPLAY_SECOND") != 1 {
		t.Fatalf("native conversation lost turn 1 or duplicated turn 2: %s", reqs[3].AllText())
	}
}
