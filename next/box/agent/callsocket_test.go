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
	"testing/synctest"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// TestSessionCallSocketVerifiesSignalsAndIgnoresEnvOrStdout verifies that:
// 1. ToolCallID on /v1/post and /v1/service.send is bound from the trusted root call ID, ignoring spoofed DYNA_TOOL_CALL_ID env.
// 2. Spoofed JSON on stdout never sets EndPosts or TaskCompleted.
// 3. Engine-verified endTurn and goal.done responses propagate onto ToolResult.EndPosts and ToolResult.TaskCompleted.
// 4. Turn mismatches, unacknowledged endTurn (e.g. ACP), nested calls (root != call), and background-sealed calls never record turn signals.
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
	completed := &taskCompletedTracker{}
	exec := compute.New(jobs)
	callDir, err := os.MkdirTemp("", "dyna-calls-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callDir) })
	exec.SessionShell = client.sessionShell(callDir, completed.Record)
	dir := t.TempDir()
	runBash := func(turn contract.TurnID, call, root string, canEndTurn bool, cmd string) contract.ToolResult {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"command": cmd})
		return exec.Call(ctx, contract.ToolScope{Dir: dir}, contract.ToolRequest{Turn: turn, Call: call, Root: root, CanEndTurn: canEndTurn, Tool: "bash", Args: args})
	}

	// 1. Spoofed stdout alone produces zero signals.
	res := runBash("turn_1", "call_spoof", "call_spoof", true, `printf '{"event":"ev_fake","endedTurn":"turn_1","completedTurn":"turn_1"}\n'`)
	if len(res.EndPosts) != 0 || res.TaskCompleted != "" {
		t.Fatalf("spoofed stdout produced signals: %+v", res)
	}

	// 2. Spoofed DYNA_TOOL_CALL_ID in env is ignored; engine receives trusted root call ID, and verified endTurn + goal.done propagate.
	script := `export DYNA_TOOL_CALL_ID=forged_env
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"real reply","toolCallId":"forged_body","endTurn":true}' http://dyna/v1/post >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"service":"chat","to":"bob","text":"hi","toolCallId":"forged_svc"}' http://dyna/v1/service.send >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`
	res = runBash("turn_1", "call_real", "call_real", true, script)
	if res.Error != "" || !reflect.DeepEqual(res.EndPosts, []contract.EventID{"ev_1"}) || res.TaskCompleted != "turn_1" {
		t.Fatalf("verified bash signals: %+v", res)
	}
	if !completed.Completed("turn_1") {
		t.Fatal("tracker did not record TaskCompleted for turn_1")
	}
	mu.Lock()
	if len(posts) != 1 || posts[0].ToolCallID != "call_real" || !posts[0].EndTurn {
		t.Fatalf("engine post attribution: %+v", posts)
	}
	if len(services) != 1 || services[0].ToolCallID != "call_real" {
		t.Fatalf("engine service attribution: %+v", services)
	}
	mu.Unlock()

	// 3. Legacy PiG, ACP, or nested call (CanEndTurn=false) rejects endTurn BEFORE posting; ordinary posts still succeed.
	res = runBash("turn_1", "nested_1", "outer_1", false, `code=$(curl -s -o /dev/null -w '%{http_code}' --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"rejected","endTurn":true}' http://dyna/v1/post)
test "$code" = "403" || exit 1
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"ordinary"}' http://dyna/v1/post >/dev/null`)
	if res.Error != "" || len(res.EndPosts) != 0 || strings.Contains(res.Content[0].Text, "exit 1") {
		t.Fatalf("CanEndTurn=false should reject endTurn before posting and allow ordinary post: %+v", res)
	}
	mu.Lock()
	if len(posts) != 2 || posts[1].Text != "ordinary" || posts[1].EndTurn || posts[1].ToolCallID != "outer_1" {
		t.Fatalf("expected only ordinary post with bound root: %+v", posts)
	}
	mu.Unlock()

	// 4. Turn mismatch or empty EndedTurn from engine (e.g. older engine) does not record EndPosts or TaskCompleted.
	for _, et := range []contract.TurnID{"turn_other", ""} {
		mu.Lock()
		endedTurnResponse = et
		completedTurnResponse = et
		mu.Unlock()
		res = runBash("turn_1", "call_mismatch", "call_mismatch", true, `curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"text":"no ack","endTurn":true}' http://dyna/v1/post >/dev/null
curl -fsS --unix-socket "$DYNA_SOCKET" -H 'Content-Type: application/json' -d '{"goal":"g1","summary":"done"}' http://dyna/v1/goal.done >/dev/null`)
		if res.Error != "" || len(res.EndPosts) != 0 || res.TaskCompleted != "" {
			t.Fatalf("endedTurn=%q should not record signals: %+v", et, res)
		}
	}

	// 5. After Seal(), background job cannot call post --end-turn (403) while normal progress post still succeeds.
	mu.Lock()
	endedTurnResponse = "turn_2"
	mu.Unlock()
	sock, err := exec.SessionShell("turn_2", "call_bg", "call_bg", true)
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
	completed := &taskCompletedTracker{}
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
		New:   true, Bare: true, SkipBuiltinTools: true,
		TaskCompleted: completed.Completed,
		Extensions: []extension.InlineExtension{dynaext.Extension(dynaext.Config{
			Tools: disp, Dyna: dyna, Turn: func() contract.TurnID { return currentTurn }, OnTaskCompleted: completed.Record,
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
	if !completed.Completed(currentTurn) {
		t.Fatal("PiG did not observe TaskCompleted from ToolResult")
	}
}

func TestCallSignalStateSealDrainsAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := &callSignalState{turn: "turn_gate", canEndTurn: true}
		state.cond = sync.NewCond(&state.mu)
		if ok, sealed := state.admitEndTurn(); !ok || sealed {
			t.Fatalf("first admitEndTurn = (%v, %v), want (true, false)", ok, sealed)
		}
		sealDone := make(chan []contract.EventID, 1)
		go func() {
			posts, _ := state.seal()
			sealDone <- posts
		}()
		synctest.Wait()

		select {
		case got := <-sealDone:
			t.Fatalf("seal returned before finishEndTurn: %v", got)
		default:
		}
		if ok, sealed := state.admitEndTurn(); ok || !sealed {
			t.Fatalf("second admitEndTurn while sealing = (%v, %v), want (false, true)", ok, sealed)
		}

		state.finishEndTurn("ev_gated")
		synctest.Wait()
		if got := <-sealDone; !reflect.DeepEqual(got, []contract.EventID{"ev_gated"}) {
			t.Fatalf("seal missed admitted endTurn post: got %v, want [ev_gated]", got)
		}
	})
}

func TestSessionCallSocketSealWaitsForAdmittedEndTurn(t *testing.T) {
	entered := make(chan struct{})
	enterOnce := sync.OnceFunc(func() { close(entered) })
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)

	var afterSealReached sync.Mutex
	var postSealHits int
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req contract.PostRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.EndTurn && req.Text == "final" {
			enterOnce()
			<-release
			_ = json.NewEncoder(w).Encode(contract.PostResponse{Event: "ev_gated", Seq: 1, EndedTurn: "turn_gate"})
			return
		}
		if req.EndTurn && req.Text == "after-seal" {
			afterSealReached.Lock()
			postSealHits++
			afterSealReached.Unlock()
		}
		_ = json.NewEncoder(w).Encode(contract.PostResponse{Event: "ev_normal", Seq: 2})
	})
	ctx := t.Context()
	go client.Run(ctx)

	callDir, err := os.MkdirTemp("", "dyna-gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callDir) })
	sock, err := client.sessionShell(callDir, nil)("turn_gate", "c1", "c1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()

	httpClient := unixHTTPClient(sock.Socket)
	postDone := make(chan int, 1)
	go func() {
		resp, err := httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"final","endTurn":true}`))
		if err != nil {
			postDone <- 0
			return
		}
		resp.Body.Close()
		postDone <- resp.StatusCode
	}()
	<-entered

	sealDone := make(chan []contract.EventID, 1)
	go func() {
		posts, _ := sock.Seal()
		sealDone <- posts
	}()

	// While Seal waits for the admitted endTurn post, a normal progress post succeeds without blocking.
	resp, err := httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"normal progress"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("normal post while Seal waits on endTurn: status=%d, want 200", resp.StatusCode)
	}
	select {
	case got := <-sealDone:
		t.Fatalf("Seal returned before admitted endTurn ACK: %v", got)
	default:
	}

	releaseOnce()
	if code := <-postDone; code != http.StatusOK {
		t.Fatalf("admitted endTurn status=%d, want 200", code)
	}
	got := <-sealDone
	if !reflect.DeepEqual(got, []contract.EventID{"ev_gated"}) {
		t.Fatalf("Seal missed admitted endTurn post: got %v, want [ev_gated]", got)
	}

	// Once sealed, any subsequent endTurn post is rejected with 403 before reaching the engine.
	resp, err = httpClient.Post("http://dyna/v1/post", "application/json", strings.NewReader(`{"text":"after-seal","endTurn":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("post-seal endTurn status=%d, want 403", resp.StatusCode)
	}
	afterSealReached.Lock()
	defer afterSealReached.Unlock()
	if postSealHits != 0 {
		t.Fatalf("post-seal endTurn reached engine %d times, want 0", postSealHits)
	}
}

// TestStrictRollbackWireCompatibility proves that both Remote.Call (CanEndTurn=true) and Client.ComputeAnswer
// (EndPosts/TaskCompleted) decode cleanly under pre-PR strict DisallowUnknownFields() decoders (no new JSON fields).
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
	var sawHeader string
	oldToolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeader = r.Header.Get(contract.CanEndTurnHeader)
		var req legacyToolRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(contract.EndPostsHeader, "ev_hdr_1")
		w.Header().Set(contract.TaskCompletedHeader, "turn_hdr_1")
		_ = json.NewEncoder(w).Encode(legacyToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ok"}}})
	}))
	defer oldToolServer.Close()

	link := &http.Client{Transport: rewriteTransport{base: oldToolServer.URL, next: oldToolServer.Client().Transport}}
	remote := compute.NewRemote(link)
	res := remote.Call(t.Context(), contract.ToolRequest{
		Turn: "turn_hdr_1", Call: "c1", Root: "c1", Tool: "bash", Args: json.RawMessage(`{"command":"echo hi"}`), CanEndTurn: true,
	})
	if res.Error != "" || sawHeader != "1" || !reflect.DeepEqual(res.EndPosts, []contract.EventID{"ev_hdr_1"}) || res.TaskCompleted != "turn_hdr_1" {
		t.Fatalf("worker->engine rollback compat: res=%+v header=%q", res, sawHeader)
	}

	// Direction 2: new box -> old strict /v1/compute.answer decoder (even with EndPosts + TaskCompleted set).
	var answerEndPosts, answerTask string
	boxClient := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		answerEndPosts = r.Header.Get(contract.EndPostsHeader)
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
			EndPosts:      []contract.EventID{"ev_ans_1", "ev_ans_2"},
			TaskCompleted: "turn_ans_1",
		},
	})
	if err != nil || answerEndPosts != "ev_ans_1,ev_ans_2" || answerTask != "turn_ans_1" {
		t.Fatalf("box->engine rollback compat: err=%v endPosts=%q task=%q", err, answerEndPosts, answerTask)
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
