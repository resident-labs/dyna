package dynaext

import (
	"context"
	"fmt"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/harness/acp"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// session is a session with the extension.
type session struct {
	harness *pig.Harness
	model   *pigtest.Model
	dir     string
	tools   *recorder
	turns   atomic.Int32 // the turns run, each with an ID of its own
}

// recorder records each workspace call the session makes and the executor's result.
type recorder struct {
	compute.Dispatcher
	mu    sync.Mutex
	calls []recorded
}

type recorded struct {
	req    contract.ToolRequest
	result contract.ToolResult
}

func (r *recorder) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	result := r.Dispatcher.Call(ctx, req)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recorded{req, result})
	return result
}

func (r *recorder) recorded() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// turnID is the ID of the turn running now, as the box's runner gives it.
func (b *session) turnID() contract.TurnID {
	return contract.TurnID(fmt.Sprintf("turn_%d", b.turns.Load()))
}

// serve runs the MCP server of the tools.
func serve(t *testing.T, tools []compute.Tool, turn func() contract.TurnID) []acp.MCPServer {
	sandbox := sandboxmcp.New(tools, turn)
	sandbox.ServePiG()
	server := httptest.NewServer(sandbox)
	t.Cleanup(server.Close)
	return []acp.MCPServer{{Name: "sandbox", URL: server.URL}}
}

func newSession(t *testing.T, script ...[]pigtest.Block) *session {
	t.Helper()
	return newSessionShell(t, shell.Config{After: time.After}, script...)
}
func newSessionShell(t *testing.T, config shell.Config, script ...[]pigtest.Block) *session {
	t.Helper()
	b := &session{model: pigtest.NewModel(script...), dir: t.TempDir()}
	server := shell.New(config)

	b.tools = &recorder{Dispatcher: compute.New(server).Bind(contract.ToolScope{Dir: b.dir})}
	t.Cleanup(func() { server.Close() })
	agentDir := pigtest.AgentDir(t, b.model, "")
	var err error
	b.harness, err = pig.Open(context.Background(), pig.Config{
		Dir:        b.dir,
		AgentDir:   agentDir,
		SessionDir: filepath.Join(agentDir, "sessions"),
		Model:      contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		Bare:       true, SkipBuiltinTools: true, Tools: contract.CoreTools,
		Extensions: []extension.InlineExtension{Images(nil)}, Servers: serve(t, compute.Tools(b.tools, false, nil), b.turnID),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.harness.Close() })
	return b
}

// turn runs a turn with the texts as its inputs, in order.
func (b *session) turn(t *testing.T, texts ...string) contract.TurnEnded {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inputs := make([]contract.TurnInput, len(texts))
	for i, text := range texts {
		inputs[i] = contract.TurnInput{Delivery: contract.DeliverySeq(i + 1), Text: text}
	}
	b.turns.Add(1)
	result, err := b.harness.Start(ctx, b.turnID(), inputs, func() {})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// toolResult is the text of the tool result in the nth request's last message.
func (b *session) toolResult(t *testing.T, n int) string {
	t.Helper()
	messages := b.model.Requests()[n].Messages
	return string(messages[len(messages)-1])
}

func TestBashRunsInTheSessionTree(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"pwd; exit 3"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "where am I")
	if got := b.toolResult(t, 1); !strings.Contains(got, b.dir) || !strings.Contains(got, ": exit 3]") || strings.Contains(got, `"is_error":true`) {
		t.Fatalf("tool result %s", got)
	}
}

// The model reads the end of a long output, and the whole output is in the file the note names.
func TestALongOutputIsCutToItsEnd(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"seq -w 000000001 000020000"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "count")
	got := b.toolResult(t, 1)
	if len(got) > 14<<10 || strings.Contains(got, `000000001\n`) || !strings.Contains(got, `\n000020000\n`) {
		t.Fatalf("not cut to its end: %.200s", got)
	}
	_, after, ok := strings.Cut(got, "Full output: ")
	path, _, _ := strings.Cut(after, " ")
	whole, err := os.ReadFile(path)
	if !ok || err != nil || !strings.HasPrefix(string(whole), "000000001\n000000002\n") {
		t.Fatalf("full output at %q: %v", path, err)
	}
}

func TestReadCapsLeaveContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, text, notice string
	}{
		{"lines", strings.Repeat("short\n", 1100), "Showing lines 1-1000 of 1100. Use offset=1001"},
		{"bytes", strings.Repeat(strings.Repeat("x", 1023)+"\n", 30), "Showing lines 1-25 of 30 (25.0KB limit). Use offset=26"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSession(t, []pigtest.Block{{Tool: "read", Input: `{"path":"large.txt"}`}}, []pigtest.Block{{Text: "ok"}})
			if err := os.WriteFile(filepath.Join(b.dir, "large.txt"), []byte(strings.TrimSuffix(tc.text, "\n")), 0600); err != nil {
				t.Fatal(err)
			}
			b.turn(t, "read it")
			if got := b.toolResult(t, 1); !strings.Contains(got, tc.notice) {
				t.Fatalf("missing %q at end of result: %s", tc.notice, got[max(0, len(got)-160):])
			}
			for _, tool := range b.model.Requests()[0].Tools {
				if strings.Contains(string(tool), `"name":"read"`) && !strings.Contains(string(tool), "1000 lines or 25.0KB") {
					t.Fatalf("incorrect read description: %s", tool)
				}
			}
		})
	}
}

func TestJobListsTheBackgroundJobs(t *testing.T) {
	b := newSession(t, []pigtest.Block{{Tool: "bash", Input: `{"command":"echo listed"}`}}, []pigtest.Block{{Tool: "job", Input: `{"action":"list"}`}}, []pigtest.Block{{Text: "ok"}})
	b.turn(t, "list")
	if got := b.toolResult(t, 2); !strings.Contains(got, `\texit 0\techo listed`) {
		t.Fatalf("tool result %s", got)
	}
}
