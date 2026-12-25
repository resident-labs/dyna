package dynaext

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Stopping a turn in the middle of a command ends the turn. A workflow agent's command stops with it, and a session's goes
// on as a job.
func TestStoppingATurnDuringACommand(t *testing.T) {
	for name, scope := range map[string]contract.ToolScope{
		"session":        {},
		"workflow agent": {Worker: true, Tools: contract.AgentTools, Agent: "agent_1"},
	} {
		t.Run(name, func(t *testing.T) {
			model := pigtest.NewModel([]pigtest.Block{{Tool: "bash", Input: `{"command":"echo $$ > pid.new; mv pid.new pid; exec sleep 300"}`}}, []pigtest.Block{{Text: "after"}})
			scope.Dir = t.TempDir()
			jobs := shell.New(shell.Config{After: time.After, Report: func(contract.ShellJobEndedRequest) error { return nil }})
			t.Cleanup(jobs.Close)
			exec := compute.New(jobs)
			exec.AgentShell = func(context.Context, contract.AgentID) (string, error) { return "", nil }
			agentDir := pigtest.AgentDir(t, model, "")
			names := scope.Tools
			if names == nil {
				names = contract.CoreTools
			}
			h, err := pig.Open(t.Context(), pig.Config{
				Dir: scope.Dir, AgentDir: agentDir, SessionDir: filepath.Join(agentDir, "sessions"), Bare: true, SkipBuiltinTools: true, Tools: names,
				Model:   contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
				Servers: serve(t, compute.Tools(exec.Bind(scope), scope.Worker, scope.Tools), func() contract.TurnID { return "turn_1" }),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			type outcome struct {
				result contract.TurnEnded
				err    error
			}
			ended := make(chan outcome, 1)
			go func() {
				result, err := h.Start(t.Context(), "turn_1", []contract.TurnInput{{Delivery: 1, Text: "run"}}, func() {})
				ended <- outcome{result, err}
			}()
			var pid int
			waitFor(t, "the command to start", func() bool {
				data, err := os.ReadFile(filepath.Join(scope.Dir, "pid"))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				return err == nil
			})
			if err := h.Abort(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-ended:
				if got.err != nil || got.result.Outcome != contract.TurnStopped {
					t.Fatalf("turn ended %+v, %v", got.result, got.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the turn did not end")
			}
			if n := len(model.Requests()); n != 1 {
				t.Fatalf("%d requests", n)
			}
			gone := func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
			if scope.Worker {
				waitFor(t, "the command to stop", gone)
				return
			}
			listed := exec.Call(t.Context(), scope, contract.ToolRequest{Turn: "turn_2", Call: "c", Tool: "job", Args: []byte(`{"action":"list"}`)})
			if gone() || len(listed.Content) != 1 || !strings.Contains(listed.Content[0].Text, "sleep 300") {
				t.Fatalf("the session's command is not a job: %+v", listed)
			}
		})
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 s for %s", what)
		}
	}
}
