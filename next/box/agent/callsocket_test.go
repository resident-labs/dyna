package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// TestSessionCallSocketVerifiesSignalsAndIgnoresEnvOrStdout verifies that:
// 1. ToolCallID on /v1/post and /v1/service.send is bound from the trusted root call ID, ignoring spoofed DYNA_TOOL_CALL_ID env.
// 2. Spoofed JSON on stdout never sets TaskCompleted.
// 3. Engine-verified goal.done responses propagate onto ToolResult.TaskCompleted, unless the turn differs.
// 4. A post that still carries endTurn is sent like any other, from the foreground and from a background job.
func TestSessionCallSocketVerifiesSignalsAndIgnoresEnvOrStdout(t *testing.T) {
	var mu sync.Mutex
	var posts []contract.PostRequest
	var services []contract.ServiceSendRequest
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
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(contract.PostResponse{Event: contract.EventID(fmt.Sprintf("ev_%d", n)), Seq: int64(n)})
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
	completed := &taskCompletedTracker{}
	exec := compute.New(jobs)
	callDir, err := os.MkdirTemp("", "dyna-calls-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callDir) })
	exec.SessionShell = client.sessionShell(callDir, completed.Record)
	dir := t.TempDir()
	runBash := func(turn contract.TurnID, call, root, cmd string) contract.ToolResult {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"command": cmd})
		return exec.Call(ctx, contract.ToolScope{Dir: dir}, contract.ToolRequest{Turn: turn, Call: call, Root: root, Tool: "bash", Args: args})
	}

	// 1. Spoofed stdout alone produces zero signals.
	res := runBash("turn_1", "call_spoof", "call_spoof", `printf '{"completedTurn":"turn_1"}\n'`)
	if res.TaskCompleted != "" {
		t.Fatalf("spoofed stdout produced signals: %+v", res)
	}

	// 2. Spoofed DYNA_TOOL_CALL_ID in env is ignored; engine receives trusted root call ID, and verified goal.done propagates.
	script := `export DYNA_TOOL_CALL_ID=forged_env
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"real reply","toolCallId":"forged_body","endTurn":true}' http://dyna/v1/post >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"service":"chat","to":"bob","text":"hi","toolCallId":"forged_svc"}' http://dyna/v1/service.send >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`
	res = runBash("turn_1", "call_real", "call_real", script)
	if res.Error != "" || res.TaskCompleted != "turn_1" {
		t.Fatalf("verified bash signals: %+v", res)
	}
	if !completed.Completed("turn_1") {
		t.Fatal("tracker did not record TaskCompleted for turn_1")
	}
	mu.Lock()
	if len(posts) != 1 || posts[0].ToolCallID != "call_real" {
		t.Fatalf("engine post attribution: %+v", posts)
	}
	if len(services) != 1 || services[0].ToolCallID != "call_real" {
		t.Fatalf("engine service attribution: %+v", services)
	}
	mu.Unlock()

	// 3. A nested call's post is linked to the model's own call.
	res = runBash("turn_1", "nested_1", "outer_1", `curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"ordinary"}' http://dyna/v1/post >/dev/null`)
	mu.Lock()
	if res.Error != "" || len(posts) != 2 || posts[1].Text != "ordinary" || posts[1].ToolCallID != "outer_1" {
		t.Fatalf("nested post: %+v %+v", res, posts)
	}
	completedTurnResponse = "turn_other"
	mu.Unlock()

	// 4. A completion of another turn is not recorded.
	res = runBash("turn_1", "call_mismatch", "call_mismatch", `curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`)
	if res.Error != "" || res.TaskCompleted != "" {
		t.Fatalf("another turn's completion was recorded: %+v", res)
	}

	// 5. A background job may still post, with or without the old flag.
	sock, err := exec.SessionShell("turn_2", "call_bg", "call_bg")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Seal()
	httpClient := unixHTTPClient(sock.Socket)
	for _, body := range []string{`{"text":"late end","endTurn":true}`, `{"text":"bg progress"}`} {
		resp, err := httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sealed post %s: status %d, want 200", body, resp.StatusCode)
		}
	}
}

// Seal waits for a goal.done the command already sent, and a later one no longer counts.
func TestSealWaitsForAnAdmittedGoalDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := &callSignalState{turn: "turn_gate"}
		state.cond = sync.NewCond(&state.mu)
		if !state.admitGoalDone() {
			t.Fatal("a foreground goal.done was not admitted")
		}
		sealed := make(chan contract.TurnID, 1)
		go func() { sealed <- state.seal() }()
		synctest.Wait()
		select {
		case <-sealed:
			t.Fatal("seal returned before the engine answered")
		default:
		}
		if state.admitGoalDone() {
			t.Fatal("admitted a goal.done while sealing")
		}
		state.finishGoalDone("turn_gate")
		if got := <-sealed; got != "turn_gate" {
			t.Fatalf("seal missed the completion: %q", got)
		}
	})
}

func TestSessionCallSocketCleansUpOnRejectedRun(t *testing.T) {
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	ctx := t.Context()
	go client.Run(ctx)

	jobs := shell.New(shell.Config{After: time.After})
	defer jobs.Close()
	exec := compute.New(jobs)
	callDir, err := os.MkdirTemp("", "dyna-reject-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callDir) })
	exec.SessionShell = client.sessionShell(callDir, nil)
	dir := t.TempDir()

	for _, tc := range []struct {
		name string
		args string
	}{
		{"blank command", `{"command":"   "}`},
		{"negative timeout", `{"command":"echo hi","timeout":-1}`},
		{"excessive timeout", `{"command":"echo hi","timeout":99999}`},
		{"wait only", `{"command":"sleep 5"}`},
		{"missing cwd", `{"command":"echo hi","cwd":"/nonexistent-dyna-cwd-test"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := exec.Call(ctx, contract.ToolScope{Dir: dir}, contract.ToolRequest{
				Turn: "turn_reject", Call: "c_" + tc.name, Root: "c_" + tc.name, Tool: "bash", Args: json.RawMessage(tc.args),
			})
			if res.Error == "" {
				t.Fatalf("expected rejection for %s, got %+v", tc.name, res)
			}
			entries, err := os.ReadDir(callDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("leaked call socket(s) after rejected %s: %v", tc.name, entries)
			}
		})
	}
}

func TestPiGBashTaskCompletedFromToolResult(t *testing.T) {
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "bash", Input: `{"command":"dyna goal done"}`}},
		[]pigtest.Block{{Text: "should never run"}},
	)
	dir := t.TempDir()
	agentDir := pigtest.AgentDir(t, model, "")
	sessions := t.TempDir()
	completed := &taskCompletedTracker{}
	disp := computeDispatcherFunc(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		return contract.ToolResult{
			Content:       []contract.ToolContent{{Type: "text", Text: "done"}},
			TaskCompleted: req.Turn,
		}
	})
	var currentTurn contract.TurnID = "turn_pig_1"
	h, err := pig.Open(t.Context(), pig.Config{
		Dir: dir, AgentDir: agentDir, SessionDir: sessions,
		Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		New:   true, Bare: true, SkipBuiltinTools: true,
		TaskCompleted: completed.Completed,
		Extensions: []extension.InlineExtension{dynaext.Workspace(dynaext.Config{
			Tools: sessionTools(disp), Turn: func() contract.TurnID { return currentTurn }, OnTaskCompleted: completed.Record,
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
	if res.Outcome != contract.TurnCompleted || res.Final != "" {
		t.Fatalf("PiG bash goal.done result: %+v", res)
	}
	if !completed.Completed(currentTurn) {
		t.Fatal("PiG did not observe TaskCompleted from ToolResult")
	}
}

// TestStrictRollbackWireCompatibility proves that both Remote.Call and Client.ComputeAnswer
// (TaskCompleted) decode cleanly under pre-PR strict DisallowUnknownFields() decoders (no new JSON fields).
func TestStrictRollbackWireCompatibility(t *testing.T) {
	type legacyToolRequest struct {
		Turn        contract.TurnID       `json:"turn"`
		Call        string                `json:"call"`
		Root        string                `json:"root,omitempty"`
		Tool        string                `json:"tool"`
		Args        json.RawMessage       `json:"args"`
		ImageResize *contract.ImageResize `json:"imageResize,omitempty"`
		TextOnly    bool                  `json:"textOnly,omitempty"`
	}
	type legacyToolResult struct {
		Content    []contract.ToolContent `json:"content,omitempty"`
		Details    json.RawMessage        `json:"details,omitempty"`
		Structured json.RawMessage        `json:"structured,omitempty"`
		IsError    bool                   `json:"isError,omitempty"`
		Error      string                 `json:"error,omitempty"`
	}
	type legacyComputeAnswer struct {
		ID        string                    `json:"id"`
		Workspace string                    `json:"workspace"`
		Error     *contract.Error           `json:"error,omitempty"`
		Tool      *legacyToolResult         `json:"tool,omitempty"`
		Files     map[string][]byte         `json:"files,omitempty"`
		Attach    *contract.TurnInput       `json:"attach,omitempty"`
		Jobs      []contract.ShellJobID     `json:"jobs,omitempty"`
		HostJobs  []contract.ShellJobID     `json:"hostJobs,omitempty"`
		Context   []contract.ContextSection `json:"context,omitempty"`
		MCP       json.RawMessage           `json:"mcp,omitempty"`
	}

	// Direction 1: new worker -> old strict /v1/tool.call decoder.
	oldToolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req legacyToolRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(contract.TaskCompletedHeader, "turn_hdr_1")
		_ = json.NewEncoder(w).Encode(legacyToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ok"}}})
	}))
	defer oldToolServer.Close()

	link := &http.Client{Transport: rewriteTransport{base: oldToolServer.URL, next: oldToolServer.Client().Transport}}
	remote := compute.NewRemote(link)
	res := remote.Call(t.Context(), contract.ToolRequest{
		Turn: "turn_hdr_1", Call: "c1", Root: "c1", Tool: "bash", Args: json.RawMessage(`{"command":"echo hi"}`),
	})
	if res.Error != "" || res.TaskCompleted != "turn_hdr_1" {
		t.Fatalf("worker->engine rollback compat: res=%+v", res)
	}

	// Direction 2: new box -> old strict /v1/compute.answer decoder (even with TaskCompleted set).
	var answerTask string
	boxClient := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		answerTask = r.Header.Get(contract.TaskCompletedHeader)
		var req legacyComputeAnswer
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	go boxClient.Run(t.Context())
	err := boxClient.ComputeAnswer(t.Context(), contract.ComputeAnswerRequest{
		ID: "call_1", Workspace: "ws_1",
		Tool: &contract.ToolResult{
			Content:       []contract.ToolContent{{Type: "text", Text: "done"}},
			TaskCompleted: "turn_ans_1",
		},
	})
	if err != nil || answerTask != "turn_ans_1" {
		t.Fatalf("box->engine rollback compat: err=%v task=%q", err, answerTask)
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

func TestContextPromptIsBoundToTheMainShell(t *testing.T) {
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req contract.ContextPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Workspace != "here" || req.Turn != "now" {
			t.Errorf("unbound request %+v: %v", req, err)
		}
		_, _ = w.Write([]byte(req.Section))
	})
	client.workspace = "here"
	main := client.sessionCallHandler(&callSignalState{turn: "now"})
	agent := client.agentSocketHandler("agent")
	for _, section := range []string{"preamble", "skills"} {
		request := func(h http.Handler) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/context.prompt", strings.NewReader(`{"turn":"forged","workspace":"other","section":"`+section+`"}`)))
			return w
		}
		if w := request(main); w.Code != http.StatusOK || w.Body.String() != section {
			t.Fatalf("main: %d %s", w.Code, w.Body.String())
		}
		if w := request(agent); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "workflow agents") {
			t.Fatalf("agent: %d %s", w.Code, w.Body.String())
		}
	}
}
