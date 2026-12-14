package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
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
