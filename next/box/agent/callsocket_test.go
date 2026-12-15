package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// TestSessionCallSocketVerifiesSignalsAndIgnoresEnvOrStdout verifies that:
// 1. ToolCallID on /v1/post and /v1/service.send is bound from the trusted root call ID, ignoring spoofed DYNA_TOOL_CALL_ID env.
// 2. Spoofed JSON on stdout never sets EndPosts or TaskCompleted.
// 3. Engine-verified endTurn and goal.done responses propagate onto ToolResult.EndPosts and ToolResult.TaskCompleted.
// 4. Turn mismatches, nested calls (root != call), and background-sealed calls never record turn signals.
func TestSessionCallSocketVerifiesSignalsAndIgnoresEnvOrStdout(t *testing.T) {
	var mu sync.Mutex
	var posts []contract.PostRequest
	var services []contract.ServiceSendRequest
	var endedTurnResponse contract.TurnID = "turn_1"
	var completedTurnResponse contract.TurnID = "turn_1"

	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/" + string(contract.MethodPost):
			var req contract.PostRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			posts = append(posts, req)
			n := len(posts)
			et := endedTurnResponse
			mu.Unlock()
			resp := contract.PostResponse{Event: contract.EventID(fmt.Sprintf("ev_%d", n)), Seq: int64(n)}
			if req.EndTurn {
				resp.EndedTurn = et
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/" + string(contract.MethodGoalDone):
			mu.Lock()
			ct := completedTurnResponse
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(contract.GoalDoneResponse{CompletedTurn: ct})
		case "/v1/" + string(contract.MethodServiceSend):
			var req contract.ServiceSendRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			services = append(services, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(contract.ServiceSendResponse{ID: "svc_1"})
		default:
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	go client.Run(ctx)

	jobs := shell.New(shell.Config{After: time.After})
	defer jobs.Close()
	signals := &turnSignals{}
	exec := compute.New(jobs)
	callDir, err := os.MkdirTemp("", "dyna-calls-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callDir) })
	exec.SessionShell = client.sessionShell(callDir, signals.RecordTaskCompleted)
	dir := t.TempDir()
	runBash := func(turn contract.TurnID, call, root, cmd string) contract.ToolResult {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"command": cmd})
		return exec.Call(ctx, contract.ToolScope{Dir: dir}, contract.ToolRequest{Turn: turn, Call: call, Root: root, Tool: "bash", Args: args})
	}

	// 1. Spoofed stdout alone produces zero signals.
	res := runBash("turn_1", "call_spoof", "call_spoof", `printf '{"event":"ev_fake","endedTurn":"turn_1","completedTurn":"turn_1"}\n'`)
	if len(res.EndPosts) != 0 || res.TaskCompleted != "" {
		t.Fatalf("spoofed stdout produced signals: %+v", res)
	}

	// 2. Spoofed DYNA_TOOL_CALL_ID in env is ignored; engine receives trusted root call ID, and verified endTurn + goal.done propagate.
	script := `export DYNA_TOOL_CALL_ID=forged_env
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"real reply","toolCallId":"forged_body","endTurn":true}' http://dyna/v1/post >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"service":"chat","to":"bob","text":"hi","toolCallId":"forged_svc"}' http://dyna/v1/service.send >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`
	res = runBash("turn_1", "call_real", "call_real", script)
	if res.Error != "" || !reflect.DeepEqual(res.EndPosts, []contract.EventID{"ev_1"}) || res.TaskCompleted != "turn_1" {
		t.Fatalf("verified bash signals: %+v", res)
	}
	if !signals.TaskCompleted("turn_1") {
		t.Fatal("signals did not record TaskCompleted for turn_1")
	}
	mu.Lock()
	if len(posts) != 1 || posts[0].ToolCallID != "call_real" || !posts[0].EndTurn {
		t.Fatalf("engine post attribution: %+v", posts)
	}
	if len(services) != 1 || services[0].ToolCallID != "call_real" {
		t.Fatalf("engine service attribution: %+v", services)
	}
	mu.Unlock()

	// 3. Nested call (root != call) strips endTurn and produces no EndPosts.
	res = runBash("turn_1", "nested_1", "outer_1", `curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"nested","endTurn":true}' http://dyna/v1/post >/dev/null`)
	if res.Error != "" || len(res.EndPosts) != 0 {
		t.Fatalf("nested call should not end turn: %+v", res)
	}
	mu.Lock()
	if len(posts) != 2 || posts[1].EndTurn || posts[1].ToolCallID != "outer_1" {
		t.Fatalf("nested post should strip endTurn and bind root: %+v", posts[1])
	}
	mu.Unlock()

	// 4. Turn mismatch from engine does not record EndPosts or TaskCompleted.
	mu.Lock()
	endedTurnResponse = "turn_other"
	completedTurnResponse = "turn_other"
	mu.Unlock()
	res = runBash("turn_1", "call_mismatch", "call_mismatch", `curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"wrong turn","endTurn":true}' http://dyna/v1/post >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`)
	if res.Error != "" || len(res.EndPosts) != 0 || res.TaskCompleted != "" {
		t.Fatalf("mismatched turn should not record signals: %+v", res)
	}

	// 5. After Seal(), background job cannot call post --end-turn (403) while normal progress post still succeeds.
	mu.Lock()
	endedTurnResponse = "turn_2"
	mu.Unlock()
	sock, err := exec.SessionShell("turn_2", "call_bg", "call_bg")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Seal()
	httpClient := unixHTTPClient(sock.Socket)
	resp, err := httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"late end","endTurn":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("sealed endTurn status = %d, want 403", resp.StatusCode)
	}
	resp, err = httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"bg progress"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sealed normal post status = %d, want 200", resp.StatusCode)
	}
}

func TestAgentSocketRejectsEndTurn(t *testing.T) {
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("workflow agent endTurn should not reach engine: %s", r.URL.Path)
	})
	ctx := t.Context()
	go client.Run(ctx)
	sock, err := client.agentSocket(ctx, t.TempDir(), "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	httpClient := unixHTTPClient(sock)
	resp, err := httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"hi","endTurn":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("workflow agent endTurn status = %d, want 403", resp.StatusCode)
	}
}

func TestPiGBashEndPostAndTaskCompletedFromToolResult(t *testing.T) {
	model := pigtest.NewModel(
		[]pigtest.Block{{Text: "sending reply"}, {Tool: "bash", Input: `{"command":"dyna post --end-turn"}`}},
		[]pigtest.Block{{Text: "should never run"}},
	)
	dir := t.TempDir()
	agentDir := pigtest.AgentDir(t, model, "")
	sessions := t.TempDir()
	dyna, err := dynamcp.New(func(context.Context, contract.Method, []byte) ([]byte, *contract.Error) {
		return []byte(`{}`), nil
	}, nil, post.Preparer{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	signals := &turnSignals{}
	disp := computeDispatcherFunc(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		return contract.ToolResult{
			Content:       []contract.ToolContent{{Type: "text", Text: "ev_cli_1"}},
			EndPosts:      []contract.EventID{"ev_cli_1"},
			TaskCompleted: req.Turn,
		}
	})
	var currentTurn contract.TurnID = "turn_pig_1"
	h, err := pig.Open(t.Context(), pig.Config{
		Dir: dir, AgentDir: agentDir, SessionDir: sessions,
		Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		New: true, Bare: true, SkipBuiltinTools: true,
		TaskCompleted: signals.TaskCompleted,
		Extensions: []extension.InlineExtension{dynaext.Extension(dynaext.Config{
			Tools: disp, Dyna: dyna, Turn: func() contract.TurnID { return currentTurn }, OnTaskCompleted: signals.RecordTaskCompleted,
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.Start(t.Context(), currentTurn, []contract.TurnInput{{Text: "go"}}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != contract.TurnCompleted || res.Final != "" || !reflect.DeepEqual(res.EndPosts, []contract.EventID{"ev_cli_1"}) {
		t.Fatalf("PiG bash endTurn result: %+v", res)
	}
	if !signals.TaskCompleted(currentTurn) {
		t.Fatal("PiG did not observe TaskCompleted from ToolResult")
	}
}

func TestACPSandboxMCPAndReporterPropagateEndPosts(t *testing.T) {
	signals := &turnSignals{}
	disp := computeDispatcherFunc(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		return contract.ToolResult{
			Content:       []contract.ToolContent{{Type: "text", Text: "ev_acp_1"}},
			EndPosts:      []contract.EventID{"ev_acp_1"},
			TaskCompleted: req.Turn,
		}
	})
	srv := sandboxmcp.New(disp, func() contract.TurnID { return "turn_acp_1" }, nil)
	srv.OnTurnSignal = signals.Record
	ts := httptest.NewServer(srv)
	defer ts.Close()

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bash","arguments":{"command":"dyna post --end-turn"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sandboxmcp call status: %d", resp.StatusCode)
	}

	var sent contract.TurnOutputRequest
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/"+string(contract.MethodTurnOutput) {
			_ = json.NewDecoder(r.Body).Decode(&sent)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	go client.Run(t.Context())
	reporter := conversationReporter{Client: client, signals: signals}
	if err := reporter.TurnOutput(t.Context(), contract.TurnEnded{Turn: "turn_acp_1", Outcome: contract.TurnCompleted, Final: "duplicate final"}); err != nil {
		t.Fatal(err)
	}
	if sent.Final != "" || !reflect.DeepEqual(sent.EndPosts, []contract.EventID{"ev_acp_1"}) {
		t.Fatalf("ACP TurnOutput did not propagate EndPosts: %+v", sent)
	}
	if !signals.TaskCompleted("turn_acp_1") {
		t.Fatal("ACP signals did not record TaskCompleted")
	}
}

type computeDispatcherFunc func(context.Context, contract.ToolRequest) contract.ToolResult

func (f computeDispatcherFunc) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	return f(ctx, req)
}

func unixHTTPClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
}
