package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
	"github.com/resident-labs/dyna/harness/agy/handoff"
	"github.com/resident-labs/dyna/harness/pig"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeagent.EnvVar) != "" {
		fakeagent.Run(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

// rig is one test's agent: its message log and the hooks' calls.
type rig struct {
	log     string
	notices chan string
}

func scopedDyna() []MCPServer {
	return []MCPServer{{Name: "dyna", URL: "http://127.0.0.1:7781/dyna/", Headers: map[string]string{"X-Dyna-Conversation": "scoped"}}}
}

// open starts a harness on the fake agent, which is this test binary run again as `agy acp`.
func open(t *testing.T, env map[string]string, edit func(*Config)) (*Harness, *rig, Config) {
	t.Helper()
	r := &rig{log: filepath.Join(t.TempDir(), "agent.log"), notices: make(chan string, 8)}
	t.Setenv(fakeagent.EnvVar, "1")
	t.Setenv("FAKE_AGY_LOG", r.log)
	for k, v := range env {
		t.Setenv(k, v)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := Config{
		Binary: exe, GeminiDir: t.TempDir(), Dir: t.TempDir(), SessionDir: t.TempDir(), New: true, LegacyBox: true,
		Model:         contract.ModelChoice{ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow},
		Instructions:  "be Dyna",
		MCPServers:    scopedDyna(),
		CancelTimeout: 300 * time.Millisecond,
		Notice:        func(s string) { r.notices <- s },
	}
	if edit != nil {
		edit(&c)
	}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h, r, c
}

type logged struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

func (r *rig) messages(t *testing.T) []logged {
	t.Helper()
	data, _ := os.ReadFile(r.log)
	var out []logged
	for _, line := range bytes.Split(data, []byte("\n")) {
		var m logged
		if json.Unmarshal(line, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (r *rig) calls(t *testing.T, method string) []logged {
	var out []logged
	for _, m := range r.messages(t) {
		if m.Method == method {
			out = append(out, m)
		}
	}
	return out
}

// prompts are the text blocks of each session/prompt the agent received.
func (r *rig) prompts(t *testing.T) [][]string {
	var out [][]string
	for _, m := range r.calls(t, "session/prompt") {
		var p struct{ Prompt []struct{ Text string } }
		json.Unmarshal(m.Params, &p)
		var texts []string
		for _, b := range p.Prompt {
			texts = append(texts, b.Text)
		}
		out = append(out, texts)
	}
	return out
}

func input(delivery int64, text string) contract.TurnInput {
	return contract.TurnInput{Delivery: contract.DeliverySeq(delivery), Text: text}
}

func start(t *testing.T, h *Harness, turn string, inputs ...contract.TurnInput) contract.TurnEnded {
	t.Helper()
	res, err := h.Start(context.Background(), contract.TurnID(turn), inputs, func() {})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return res
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTurnWithToolCallsMirrorsPiTranscript(t *testing.T) {
	h, r, c := open(t, nil, nil)
	var mu sync.Mutex
	var labels []string
	var finished []contract.ToolFinished
	h.Activity = func(_ contract.TurnID, kind contract.ActivityKind, label string) {
		mu.Lock()
		defer mu.Unlock()
		if kind == contract.ActivityTool {
			labels = append(labels, label)
		}
	}
	h.Finished = func(_ contract.TurnID, f contract.ToolFinished) {
		mu.Lock()
		finished = append(finished, f)
		mu.Unlock()
	}
	res := start(t, h, "turn1", input(1, "tool"))
	if res.Outcome != contract.TurnCompleted || res.Final != "tool done" {
		t.Fatalf("result = %+v", res)
	}
	// Usage: input = inputTokens + cachedReadTokens (T3), the rest as reported.
	if u := res.Usage; u.Model != "gemini-3.8-flash" || u.InputTokens != 150 || u.OutputTokens != 20 || u.CacheReadTokens != 50 || u.CacheWriteTokens != 5 {
		t.Fatalf("usage = %+v", u)
	}
	mu.Lock()
	if len(labels) != 1 || labels[0] != "run_command ls" || len(finished) != 1 || finished[0].Call != "call_1" {
		t.Fatalf("activity %v finished %v", labels, finished)
	}
	mu.Unlock()
	file, err := os.Open(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	items, _, _, err := pig.ReadTranscript(file, map[contract.DeliverySeq]contract.TurnID{1: "turn1"}, "agy", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Kind != contract.TranscriptText || items[0].Text != "looking" ||
		items[1].Kind != contract.TranscriptTool || items[1].Tool != "run_command" || items[1].Output != "a.txt\n" || items[1].Ended == nil ||
		items[2].Text != "tool done" {
		t.Fatalf("items = %+v", items)
	}
	if strings.Contains(items[1].Arguments, "toolSummary") || !strings.Contains(items[1].Arguments, `"CommandLine":"ls"`) {
		t.Fatalf("arguments = %s", items[1].Arguments)
	}
	// agy asked permission for the command and was allowed.
	eventually(t, "the permission answer", func() bool {
		for _, m := range r.messages(t) {
			if string(m.ID) == `"perm-ls"` && strings.Contains(string(m.Result), `"optionId":"allow"`) {
				return true
			}
		}
		return false
	})
	// Launch and session parameters.
	var init struct {
		ClientInfo struct{ Name string }
	}
	json.Unmarshal(r.calls(t, "initialize")[0].Params, &init)
	if init.ClientInfo.Name != "dyna" {
		t.Fatalf("clientInfo = %+v", init)
	}
	var session struct {
		Cwd        string
		McpServers []struct{ Type, Name, URL string }
		Meta       struct {
			Antigravity struct{ SystemPrompt struct{ Append string } }
		} `json:"_meta"`
	}
	json.Unmarshal(r.calls(t, "session/new")[0].Params, &session)
	if session.Cwd != c.Dir || len(session.McpServers) != 1 || session.McpServers[0].Type != "http" || session.McpServers[0].URL != "http://127.0.0.1:7781/dyna/" ||
		session.Meta.Antigravity.SystemPrompt.Append != "" {
		t.Fatalf("session/new = %+v", session)
	}
}

func TestOpenNewAndResume(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	meta, err := readMeta(c.SessionDir)
	if err != nil || meta.SessionID != "fake-session-1" || meta.Mirror != "agy-1.jsonl" {
		t.Fatalf("meta = %+v, %v", meta, err)
	}
	// A second harness resumes the stored conversation and sets the model again, as agy's cold resume reports its default.
	c.New = false
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	var resume struct{ SessionID string }
	json.Unmarshal(r.calls(t, "session/resume")[0].Params, &resume)
	if resume.SessionID != "fake-session-1" || h2.SessionFile() != filepath.Join(c.SessionDir, "agy-1.jsonl") {
		t.Fatalf("resume %+v, file %s", resume, h2.SessionFile())
	}
	var options []string
	for _, m := range r.calls(t, "session/set_config_option") {
		options = append(options, string(m.Params))
	}
	if len(options) != 4 || !strings.Contains(options[2], `"configId":"model"`) || !strings.Contains(options[3], `"value":"low"`) {
		t.Fatalf("set_config_option calls = %v", options)
	}
	h2.Close()
	// A session agy cannot resume is replaced with a fresh one that starts from the handoff (handoff_test.go).
	t.Setenv("FAKE_AGY_MISSING", "fake-session-1")
	h3, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	if h3.SessionFile() != filepath.Join(c.SessionDir, "agy-2.jsonl") {
		t.Fatalf("file = %s", h3.SessionFile())
	}
}

func TestSessionSetupAuthenticatesAgainOnAuthRequired(t *testing.T) {
	_, r, _ := open(t, map[string]string{"FAKE_AGY_REAUTH": "1"}, nil)
	if n := len(r.calls(t, "authenticate")); n != 2 {
		t.Fatalf("authenticate calls = %d", n)
	}
	if n := len(r.calls(t, "session/new")); n != 2 {
		t.Fatalf("session/new calls = %d", n)
	}
}

func TestCancelledContextCancelsThePrompt(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := h.Start(ctx, "t1", []contract.TurnInput{input(1, "hold")}, func() { close(running) })
		done <- err
	}()
	<-running
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(r.calls(t, "session/cancel")) != 1 {
		t.Fatal("the prompt was left running")
	}
}

func TestSteerSendsSecondPrompt(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	if err := h.Steer(context.Background(), input(9, "x")); !errors.Is(err, harness.ErrNoTurn) {
		t.Fatalf("steer without a turn = %v", err)
	}
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, _ := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "hold")}, func() { close(running) })
		done <- res
	}()
	<-running
	if err := h.Steer(context.Background(), input(2, "change course")); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.Outcome != contract.TurnCompleted || !strings.Contains(res.Final, "after steer") || res.Usage.OutputTokens != 40 {
		t.Fatalf("result = %+v", res)
	}
	if got := r.prompts(t); len(got) != 2 || !strings.Contains(got[1][0], "change course") || len(r.calls(t, "session/cancel")) != 0 {
		t.Fatalf("prompts = %v", got)
	}
	for _, id := range []contract.DeliverySeq{1, 2} {
		if ok, err := h.Delivered(context.Background(), id); !ok || err != nil {
			t.Fatalf("delivered %d = %v, %v", id, ok, err)
		}
	}
	if ok, _ := h.Delivered(context.Background(), 3); ok {
		t.Fatal("delivery 3 was never sent")
	}
}

func TestSteerDoesNotConsumeSilentCheckpoint(t *testing.T) {
	h, r, c := open(t, nil, nil)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := h.Start(t.Context(), "t1", []contract.TurnInput{input(1, "hold")}, func() { close(started) })
		done <- err
	}()
	<-started
	writeCheckpoint(t, c, h.sessionID, 504)
	if err := h.Steer(t.Context(), input(2, "change course")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := lastPrompt(t, r); got != "change course" {
		t.Fatal(got)
	}
	start(t, h, "t2", input(3, "say after"))
	if got := lastPrompt(t, r); !strings.Contains(got, "<dyna_instructions>") {
		t.Fatal(got)
	}
}

func TestLegacyBoxVersionBelow151IsRefused(t *testing.T) {
	t.Setenv(fakeagent.EnvVar, "1")
	t.Setenv("FAKE_AGY_VERSION", "agy_acp_server_1.4.5")
	exe, _ := os.Executable()
	if _, err := Open(context.Background(), Config{Binary: exe, GeminiDir: t.TempDir(), Dir: t.TempDir(), SessionDir: t.TempDir(), LegacyBox: true, MCPServers: []MCPServer{{Name: "dyna", URL: "http://127.0.0.1:7781/"}}}); err == nil || !strings.Contains(err.Error(), "1.5.1") {
		t.Fatalf("err = %v", err)
	}
	for v, refused := range map[string]bool{"1.5.0": true, "v1.5.1": false, "1.6.0-beta": false, "agy_acp_server_1.5.18": false, "": false, "weird": false} {
		if (versionRefused(v) != nil) != refused {
			t.Errorf("%q refused = %v", v, !refused)
		}
	}
}

func TestUnverifiedAgyVersionsCannotAuthenticate(t *testing.T) {
	for _, version := range []string{"agy_acp_server_1.4.5", "weird", "1.5.26-beta", "1.5.27"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv(fakeagent.EnvVar, "1")
			t.Setenv("FAKE_AGY_VERSION", version)
			r := &rig{log: filepath.Join(t.TempDir(), "agent.log")}
			t.Setenv("FAKE_AGY_LOG", r.log)
			exe, _ := os.Executable()
			_, err := Open(t.Context(), Config{Binary: exe, GeminiDir: t.TempDir(), Dir: t.TempDir(), SessionDir: t.TempDir(), New: true, MCPServers: scopedDyna()})
			if err == nil || !strings.Contains(err.Error(), supportedVersion) || len(r.calls(t, "initialize")) != 1 || len(r.calls(t, "authenticate")) != 0 {
				t.Fatal(err, r.messages(t))
			}
		})
	}
}

func TestFollowUpIsHeldUntilTheResponse(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "say first one")}, func() {
		if err := h.FollowUp(context.Background(), input(2, "say second one")); err != nil {
			t.Error(err)
		}
		if err := h.FollowUp(context.Background(), input(3, "say third one")); err != nil {
			t.Error(err)
		}
	})
	if err != nil || res.Final != "first one\n\nsecond one\n\nthird one" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if got := r.prompts(t); len(got) != 3 || got[1][0] != "say second one" {
		t.Fatalf("prompts = %v", got)
	}
	if err := h.FollowUp(context.Background(), input(4, "x")); !errors.Is(err, harness.ErrNoTurn) {
		t.Fatalf("follow-up after the turn = %v", err)
	}
}

func TestClearQueueDropsHeldFollowUps(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	_, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "say only")}, func() {
		h.FollowUp(context.Background(), input(2, "say never"))
		h.ClearQueue(context.Background())
	})
	if err != nil || len(r.prompts(t)) != 1 {
		t.Fatalf("prompts = %v, %v", r.prompts(t), err)
	}
	if ok, _ := h.Delivered(context.Background(), 2); ok {
		t.Fatal("a cleared follow-up was delivered")
	}
}

func TestAbortCancelsThenWaitsForTheResponse(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "hold")}, func() { close(running) })
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	<-running
	if err := h.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.Outcome != contract.TurnStopped {
		t.Fatalf("result = %+v", res)
	}
	if len(r.calls(t, "session/cancel")) != 1 {
		t.Fatal("no session/cancel")
	}
	if len(r.calls(t, "session/new")) != 1 {
		t.Fatal("the process was restarted although agy answered the cancel")
	}
}

func TestAbortKillsAnAgentThatIgnoresCancelAndTheNextTurnResumes(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "stubborn")}, func() { close(running) })
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	<-running
	began := time.Now()
	h.Abort(context.Background())
	if res := <-done; res.Outcome != contract.TurnStopped {
		t.Fatalf("result = %+v", res)
	}
	if time.Since(began) < 250*time.Millisecond {
		t.Fatal("killed before the cancel timeout")
	}
	res := start(t, h, "t2", input(2, "say again"))
	if res.Outcome != contract.TurnCompleted || res.Final != "again" {
		t.Fatalf("result = %+v", res)
	}
	var resume struct{ SessionID string }
	calls := r.calls(t, "session/resume")
	if len(calls) != 1 {
		t.Fatalf("resumes = %d", len(calls))
	}
	json.Unmarshal(calls[0].Params, &resume)
	if resume.SessionID != "fake-session-1" {
		t.Fatalf("resume = %+v", resume)
	}
	select {
	case <-h.Done():
		t.Fatal("Done closed although the process restarted")
	default:
	}
}

func TestPermissionWithNoTurnIsCancelled(t *testing.T) {
	_, r, _ := open(t, map[string]string{"FAKE_AGY_STARTUP_PERMISSION": "1"}, nil)
	// No turn can take it, and Dyna has no continuation run to wait for.
	eventually(t, "the cancelled answer", func() bool { return strings.Contains(answerOf(t, r, "perm-startup"), `"cancelled"`) })
}

func TestDeliveredSurvivesACrashAndTheInputMayArriveTwice(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "crash")}, func() {}); err == nil {
		t.Fatal("a process that died mid-turn must fail the start")
	}
	if ok, _ := h.Delivered(context.Background(), 1); !ok {
		t.Fatal("the input was sent, so the ledger has it")
	}
	// Recover: the turn had not finished, so it is not settled and the runner calls Continue.
	if _, settled, err := h.Recover("t1", []contract.TurnInput{input(1, "crash")}); err != nil || settled {
		t.Fatalf("recover settled an unfinished turn: %v", err)
	}
	if _, settled, _ := h.Recover("t2", []contract.TurnInput{input(7, "x")}); settled {
		t.Fatal("an input the mirror lacks is not settled")
	}
	// The engine sends the same input again.
	if res := start(t, h, "t1", input(1, "say again")); res.Final != "again" {
		t.Fatalf("result = %+v", res)
	}
	data, _ := os.ReadFile(h.SessionFile())
	if n := strings.Count(string(data), `"deliveryId":"1"`); n != 2 {
		t.Fatalf("delivery 1 recorded %d times", n)
	}
	if res, settled, err := h.Recover("t1", []contract.TurnInput{input(1, "x")}); err != nil || !settled || res.Final != "again" {
		t.Fatalf("a finished turn is settled: %+v %v %v", res, settled, err)
	}
}

func TestContinueResumesAfterARestartMidTurn(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "crash")}, func() {}); err == nil {
		t.Fatal("the crash must fail the start")
	}
	res, err := h.Continue(context.Background(), "t1", func() {})
	if err != nil || res.Outcome != contract.TurnCompleted || res.Final != "ok" {
		t.Fatalf("continue = %+v %v", res, err)
	}
	if len(r.calls(t, "session/resume")) != 1 {
		t.Fatal("the new process did not resume the session")
	}
	prompts := r.prompts(t)
	if last := prompts[len(prompts)-1]; !strings.Contains(strings.Join(last, "\n"), "Continue where you left off.") {
		t.Fatalf("prompts = %q", prompts)
	}
	data, _ := os.ReadFile(h.SessionFile())
	if !strings.Contains(string(data), "Continue where you left off.") {
		t.Fatal("the continue prompt is not in the ledger")
	}
}

func TestQuotaFailsTheTurnWithoutRetry(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "quota")}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseModelFailed || res.ModelRetryAfterSeconds != 282 || !strings.Contains(res.Error, "exhausted") {
		t.Fatalf("result = %+v", res)
	}
	if len(r.prompts(t)) != 1 {
		t.Fatal("the harness retried a failed prompt")
	}
}

func TestRefusalAndOutputLimit(t *testing.T) {
	h, _, _ := open(t, nil, func(c *Config) { c.CollectClosingTexts = true })
	res := start(t, h, "t1", input(1, "refusal"))
	if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed {
		t.Fatalf("refusal = %+v", res)
	}
	res = start(t, h, "t2", input(2, "maxtokens"))
	if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseOutputLimit {
		t.Fatalf("max_tokens = %+v", res)
	}
	res = start(t, h, "t3", input(3, "role-limit-after"))
	if res.Cause != contract.CauseOutputLimit || !slices.Equal(res.ClosingTexts, []string{`{"answer":"ok"}`}) {
		t.Fatalf("earlier reply lost or truncated text collected: %+v", res)
	}
	res = start(t, h, "t4", input(4, "role-limit-only"))
	if res.Cause != contract.CauseOutputLimit || len(res.ClosingTexts) != 0 {
		t.Fatalf("collected the truncated reply: %+v", res)
	}
}

func TestGoogleErrorsFailTheTurnLikeT3(t *testing.T) {
	// No ban-specific handling (T3 has none): Google's own message, and a cause the engine does not retry.
	for text, want := range map[string]string{"forbidden": "The caller does not have permission", "tos": "TOS_VIOLATION", "validation": "Verify your Google account, then retry this turn. https://accounts.google.com/signin/continue?token=x"} {
		h, r, _ := open(t, nil, nil)
		res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, text)}, func() {})
		if err != nil || res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed || !strings.Contains(res.Error, want) || res.ModelRetryAfterSeconds != 0 {
			t.Fatalf("%s: %+v %v", text, res, err)
		}
		if len(r.prompts(t)) != 1 {
			t.Fatal("retried")
		}
	}
	// A 5xx fails the turn with no engine retry: T3 marks it retryable for the user and never retries itself.
	h, _, _ := open(t, nil, nil)
	res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "fivexx")}, func() {})
	if err != nil || res.Cause != contract.CauseHarnessFailed || res.Error != "backend unavailable" {
		t.Fatalf("5xx: %+v %v", res, err)
	}
}

func TestPromptRPCErrorIsAnErrorAndNotRetried(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "rpcerror")}, func() {}); err == nil || !strings.Contains(err.Error(), "failed (code") || strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if len(r.prompts(t)) != 1 {
		t.Fatal("retried")
	}
}

func TestSignInRequired(t *testing.T) {
	t.Setenv(fakeagent.EnvVar, "1")
	exe, _ := os.Executable()
	for env, want := range map[string]error{"FAKE_AGY_AUTH_FAIL": ErrSignInRequired, "FAKE_AGY_AUTH_SUBSCRIPTION": ErrSubscriptionRequired} {
		t.Setenv(env, "1")
		_, err := Open(context.Background(), Config{Binary: exe, GeminiDir: t.TempDir(), Dir: t.TempDir(), SessionDir: t.TempDir(), New: true, MCPServers: scopedDyna()})
		if !errors.Is(err, want) {
			t.Fatalf("%s: err = %v", env, err)
		}
		t.Setenv(env, "")
	}
}

func TestModelTransferAndRefusal(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res, err := h.TransferModel(context.Background(), "t1", contract.ModelChoice{ID: "gemini-4-neon", Thinking: contract.ThinkingHigh}, 0, "claude guidance")
	if err != nil || res.Path != "switched" {
		t.Fatalf("transfer = %+v %v", res, err)
	}
	calls := r.calls(t, "session/set_config_option")
	if last := string(calls[len(calls)-2].Params); !strings.Contains(last, "gemini-4-neon") {
		t.Fatalf("calls = %v", calls)
	}
	if _, err := h.TransferModel(context.Background(), "t1", contract.ModelChoice{ID: "no-such-model"}, 0, ""); !errors.Is(err, harness.ErrRefused) {
		t.Fatalf("unlisted model = %v", err)
	}
	// The refused transfer left the model alone, and the guidance rides the next prompt as a section.
	start(t, h, "t2", input(1, "say hi"))
	got := r.prompts(t)[0]
	if len(got) != 2 || !strings.Contains(got[0], "<model_instructions>\nclaude guidance\n</model_instructions>") {
		t.Fatalf("prompt = %v", got)
	}
}

func TestOpenRefusesAnUnlistedModel(t *testing.T) {
	r := &rig{}
	_ = r
	t.Setenv(fakeagent.EnvVar, "1")
	exe, _ := os.Executable()
	_, err := Open(context.Background(), Config{Binary: exe, GeminiDir: t.TempDir(), Dir: t.TempDir(), SessionDir: t.TempDir(), New: true, MCPServers: scopedDyna(), Model: contract.ModelChoice{ID: "nope"}})
	if !errors.Is(err, harness.ErrRefused) {
		t.Fatalf("err = %v", err)
	}
}

func TestPromptCarriesInstructionsOnceAndContextWhenChanged(t *testing.T) {
	agents := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(agents, []byte("rule a"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, r, _ := open(t, nil, func(c *Config) {
		c.ProjectFiles = []string{agents, filepath.Join(t.TempDir(), "missing.md")}
		c.ReadFiles = func(_ context.Context, _ contract.TurnID, paths []string) (map[string][]byte, error) {
			data, err := os.ReadFile(agents)
			return map[string][]byte{paths[0]: data}, err
		}
	})
	project := func(rule string) string {
		return "<project_context>\nProject-specific instructions and guidelines:\n\n<project_instructions path=\"" + agents + "\">\n" + rule + "\n</project_instructions>\n</project_context>"
	}
	ctx := context.Background()
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "ship it"}})
	start(t, h, "t1", input(1, "say a"))
	start(t, h, "t2", input(2, "say b"))
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "ship it"}, {Key: "dyna_time", Text: "noon"}})
	start(t, h, "t3", input(3, "say c"))
	// An AGENTS.md edit reaches the running session at its next prompt.
	if err := os.WriteFile(agents, []byte("rule b"), 0o644); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t4", input(4, "say d"))
	got := r.prompts(t)
	// First prompt holds PiG's ordered head, then the request and runtime info.
	if len(got[0]) != 2 || !strings.HasPrefix(got[0][0], "<dyna_instructions>\nbe Dyna\n\n"+transportNote+"\n\n"+project("rule a")+"\n\n<dyna_todos>\nship it\n</dyna_todos>\n</dyna_instructions>\n\n<user_request>\nsay a") ||
		!strings.HasPrefix(got[0][1], "<runtime_info>") {
		t.Fatalf("first prompt = %q", got[0])
	}
	if len(got[1]) != 1 || got[1][0] != "say b" {
		t.Fatalf("second prompt = %q", got[1])
	}
	if len(got[2]) != 2 || got[2][0] != "[Context update]\nNew section dyna_time:\n<dyna_time>\nnoon\n</dyna_time>\n[/Context update]" || got[2][1] != "say c" {
		t.Fatalf("third prompt = %q", got[2])
	}
	// It goes as a diff of what agy holds.
	edit := "[Context update]\nChanged section project_context:\n@@ -2,6 +2,6 @@\n Project-specific instructions and guidelines:\n \n <project_instructions path=\"" + agents + "\">\n-rule a\n+rule b\n </project_instructions>\n </project_context>\n[/Context update]"
	if len(got[3]) != 2 || got[3][0] != edit || got[3][1] != "say d" {
		t.Fatalf("fourth prompt = %q", got[3])
	}
	// This legacy box supplies no stable system prefix.
	if strings.Contains(string(r.calls(t, "session/new")[0].Params), "systemPrompt") {
		t.Fatal("session/new appended to the system prompt")
	}
}

func TestAChangedSectionGoesAsADiffAndIsMirroredAsPiGRecordsIt(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	ctx := context.Background()
	goal := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine"
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "project_context", Text: goal}, {Key: "dyna_time", Text: "noon"}})
	start(t, h, "t1", input(1, "say a"))
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "project_context", Text: strings.Replace(goal, "two", "2", 1) + "\nten"}, {Key: "dyna_todos", Text: "ship it"}})
	start(t, h, "t2", input(2, "say b"))
	got := r.prompts(t)
	want := "[Context update]\nChanged section project_context:\n@@ -1,6 +1,6 @@\n <project_context>\n one\n-two\n+2\n three\n four\n five\n@@ -8,4 +8,5 @@\n seven\n eight\n nine\n+ten\n </project_context>\n\n" +
		"New section dyna_todos:\n<dyna_todos>\nship it\n</dyna_todos>\n\nRemoved section dyna_time.\n[/Context update]"
	if len(got[1]) != 2 || got[1][0] != want || got[1][1] != "say b" {
		t.Fatalf("second prompt = %q", got[1])
	}
	// The mirror records the update before the input it went with, and the engine reads it as it reads PiG's.
	data, err := os.ReadFile(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	at := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, `"custom_message"`) })
	if at < 0 || strings.Count(string(data), `"custom_message"`) != 1 || !strings.Contains(lines[at+1], `"deliveryId":"2"`) {
		t.Fatalf("mirror = %s", data)
	}
	_, changes, ok := pig.ParseContextUpdate([]byte(lines[at]))
	if !ok || len(changes) != 3 || changes[0].Added != 2 || changes[0].Removed != 1 || changes[1].Change != contract.PromptSectionAdded || changes[2].Name != "dyna_time" {
		t.Fatalf("changes = %+v", changes)
	}
	// What agy holds now carries on: the next prompt with the same sections has no update.
	start(t, h, "t3", input(3, "say c"))
	if got := r.prompts(t); len(got[2]) != 1 || got[2][0] != "say c" {
		t.Fatalf("third prompt = %q", got[2])
	}
}

func TestCompactionResendsWhatAgyWasTold(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "say a"))
	if c, err := h.Compact(context.Background(), 1); err != nil || !c.Compacted {
		t.Fatalf("compact %+v %v", c, err)
	}
	start(t, h, "t2", input(2, "say b"))
	got := r.prompts(t)
	if got[1][0] != "/compact" || len(got[1]) != 1 {
		t.Fatalf("a slash command carries nothing: %q", got[1])
	}
	if len(got[2]) != 2 || !strings.Contains(got[2][0], "<user_request>\nsay b") {
		t.Fatalf("after compaction: %q", got[2])
	}
}

func TestResumedProcessKeepsAcknowledgedPrompt(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "say a"))
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	p.client.Kill()
	start(t, h, "t2", input(2, "say b"))
	if got := r.prompts(t); len(got) != 2 || !slices.Equal(got[1], []string{"say b"}) {
		t.Fatalf("prompts = %q", got)
	}
}

func TestErrorsComeFromTheSessionLogNotTheReply(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	res := start(t, h, "t1", input(1, "quotatext"))
	if res.Outcome != contract.TurnCompleted || res.Final != "Error 429, Message: quota, Status: RESOURCE_EXHAUSTED" {
		t.Fatalf("a reply that quotes an error is no failure: %+v", res)
	}
	res = start(t, h, "t2", input(2, "odd"))
	if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed || res.Error != "Antigravity stopped this turn because of an error." {
		t.Fatalf("odd error step: %+v", res)
	}
}

func TestNotFoundIsRetriedOnlyAfterTheModelAnswered(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	if res := start(t, h, "t1", input(1, "notfound")); res.Cause != contract.CauseHarnessFailed {
		t.Fatalf("before: %+v", res)
	}
	// After the model answered, T3 sends "continue" once in the same turn (adapter.ts:10242-10275); the engine retries nothing.
	res := start(t, h, "t2", input(2, "notfoundlate"))
	if res.Outcome != contract.TurnCompleted {
		t.Fatalf("after: %+v", res)
	}
	if p := r.prompts(t); len(p) != 3 || p[2][0] != "continue" {
		t.Fatalf("prompts = %q", p)
	}
	// A mid-turn steer that hits a 404 after the first prompt already answered also resumes once (T3 #46283).
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		r, _ := h.Start(context.Background(), "t3", []contract.TurnInput{input(3, "holdthink")}, func() { close(running) })
		done <- r
	}()
	<-running
	eventually(t, "thought before steer", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.turn != nil && h.turn.answered
	})
	if err := h.Steer(context.Background(), input(4, "steer404")); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.Outcome != contract.TurnCompleted {
		t.Fatalf("steer 404: %+v", res)
	}
	if p := r.prompts(t); len(p) != 6 || p[5][0] != "continue" {
		t.Fatalf("prompts after steer 404 = %q", p)
	}
}

func TestInvalidArgumentAfterSteerEndsTurn(t *testing.T) {
	for _, tc := range []struct {
		name, steer string
	}{
		{"all prompts hung with sessiondb error", "steerhang"},
		{"orphaned prompt after steer error", "steerfailorphan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, r, _ := open(t, nil, func(c *Config) { c.LegacyBox = false; c.New = true })
			h.watchEvery = 20 * time.Millisecond
			h.promptInactivity = 10 * time.Second
			if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g1"}); err != nil {
				t.Fatal(err)
			}
			running := make(chan struct{})
			done := make(chan contract.TurnEnded, 1)
			go func() {
				res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "holdthink")}, func() { close(running) })
				if err != nil {
					t.Errorf("Start error: %v", err)
				}
				done <- res
			}()
			<-running
			eventually(t, "thought before steer", func() bool {
				h.mu.Lock()
				defer h.mu.Unlock()
				return h.turn != nil && h.turn.answered
			})
			if err := h.Steer(context.Background(), input(2, tc.steer)); err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-done:
				if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed || !strings.Contains(res.Error, "Request contains an invalid argument.") {
					t.Fatalf("unexpected result: %+v", res)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("turn hung forever after INVALID_ARGUMENT on steer")
			}
			if h.StateLost() {
				t.Fatal("ending a hung prompt after a session-log error should not lose the native conversation")
			}
			// Next turn restarts the CLI and resumes the same native session.
			res := start(t, h, "t2", input(3, "say recovered"))
			if res.Outcome != contract.TurnCompleted || res.Final != "recovered" {
				t.Fatalf("next turn = %+v", res)
			}
			if len(r.calls(t, "session/resume")) != 1 || len(r.calls(t, "session/new")) != 1 {
				t.Fatalf("expected 1 session/new and 1 session/resume, got new=%d resume=%d", len(r.calls(t, "session/new")), len(r.calls(t, "session/resume")))
			}
		})
	}
}

func TestNotFoundContinueRetryIgnoresPriorErrorLog(t *testing.T) {
	t.Setenv("FAKE_AGY_CONTINUE_DELAY", "120ms")
	h, r, _ := open(t, nil, func(c *Config) { c.LegacyBox = false; c.New = true })
	h.watchEvery = 20 * time.Millisecond
	h.promptInactivity = 10 * time.Second
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g1"}); err != nil {
		t.Fatal(err)
	}
	res := start(t, h, "t1", input(1, "notfoundlate"))
	if res.Outcome != contract.TurnCompleted {
		t.Fatalf("healthy continue retry should not be killed by prior 404 log entry: %+v", res)
	}
	if h.StateLost() {
		t.Fatal("continue retry should not lose native state")
	}
	if p := r.prompts(t); len(p) != 2 || p[1][0] != "continue" {
		t.Fatalf("prompts = %q", p)
	}
}

func TestOrphanedRetryable404AfterSteerEndsTurnWithoutLosingState(t *testing.T) {
	h, r, _ := open(t, nil, func(c *Config) { c.LegacyBox = false; c.New = true })
	h.watchEvery = 20 * time.Millisecond
	h.promptInactivity = 10 * time.Second
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g1"}); err != nil {
		t.Fatal(err)
	}
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "holdthink")}, func() { close(running) })
		if err != nil {
			t.Errorf("Start error: %v", err)
		}
		done <- res
	}()
	<-running
	eventually(t, "thought before steer", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.turn != nil && h.turn.answered
	})
	if err := h.Steer(context.Background(), input(2, "steer404orphan")); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed || !strings.Contains(res.Error, "not found") {
			t.Fatalf("unexpected result: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("turn hung forever after orphaned retryable 404 steer")
	}
	if h.StateLost() {
		t.Fatal("killing orphaned prompt after retryable 404 steer must not try continue on dead CLI or lose native state")
	}
	if p := r.prompts(t); len(p) != 2 {
		t.Fatalf("expected no continue prompt after orphanedFail kill, got prompts = %q", p)
	}
	res := start(t, h, "t2", input(3, "say recovered"))
	if res.Outcome != contract.TurnCompleted || res.Final != "recovered" {
		t.Fatalf("next turn = %+v", res)
	}
	if len(r.calls(t, "session/resume")) != 1 || len(r.calls(t, "session/new")) != 1 {
		t.Fatalf("expected 1 session/new and 1 session/resume, got new=%d resume=%d", len(r.calls(t, "session/new")), len(r.calls(t, "session/resume")))
	}
}

func TestInvalidThinkingSignatureBreaksTheConversation(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res := start(t, h, "t1", input(1, "signature"))
	if res.Outcome != contract.TurnFailed || res.Cause != contract.CauseHarnessFailed {
		t.Fatalf("result %+v", res)
	}
	start(t, h, "t2", input(2, "say b"))
	if len(r.calls(t, "session/new")) != 2 {
		t.Fatalf("the next turn opens a new session: %d", len(r.calls(t, "session/new")))
	}
	// The new session starts from the recovery notice, not a replay of what the old one said.
	prompts := r.prompts(t)
	if last := strings.Join(prompts[len(prompts)-1], "\n"); !strings.Contains(last, handoff.Recovery) || strings.Contains(last, "signature") {
		t.Fatalf("the prompt carries no recovery, or replays the old conversation: %s", last)
	}
}

func TestStaleSessionUpdateIsIgnored(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	if res := start(t, h, "t1", input(1, "stale")); res.Final != "fresh" {
		t.Fatalf("final = %q", res.Final)
	}
}

func TestSettledTurnIsHeldForABackgroundCommandAndStopCancelsIt(t *testing.T) {
	h, r, _ := open(t, map[string]string{"FAKE_AGY_BG_DELAY": "300ms"}, nil)
	h.watchEvery = 20 * time.Millisecond
	res := start(t, h, "t1", input(1, "bg"))
	if res.Final != "background done" {
		t.Fatalf("the turn ended before the command: %+v", res)
	}
	// A command that never ends is bounded by the hold limit, and the turn's end leaves it running until Stop.
	h2, r2, _ := open(t, map[string]string{"FAKE_AGY_BG_DELAY": "1h"}, nil)
	h2.watchEvery, h2.holdMax = 20*time.Millisecond, 150*time.Millisecond
	res = start(t, h2, "t2", input(1, "bg"))
	if res.Outcome != contract.TurnCompleted || res.LastText != "started" {
		t.Fatalf("held turn: %+v", res)
	}
	if len(r2.calls(t, "session/cancel")) != 0 {
		t.Fatal("the end of the turn cancelled the command")
	}
	if err := h2.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "session/cancel", func() bool { return len(r2.calls(t, "session/cancel")) == 1 })
	_ = r
}

func TestPermissionModeIsPutBackToDefault(t *testing.T) {
	_, r, _ := open(t, map[string]string{"FAKE_AGY_MODE": "yolo"}, nil)
	if len(r.calls(t, "session/set_mode")) != 1 || !strings.Contains(string(r.calls(t, "session/set_mode")[0].Params), `"modeId":"default"`) {
		t.Fatal("no set_mode default")
	}
}

func TestFailedThoughtLevelRestoresTheModel(t *testing.T) {
	h, r, _ := open(t, map[string]string{"FAKE_AGY_FAIL_THOUGHT": "1"}, func(c *Config) { c.Model.Thinking = "" })
	_, err := h.TransferModel(context.Background(), "t", contract.ModelChoice{ID: "gemini-4-neon", Thinking: contract.ThinkingLow}, 0, "")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	calls := r.calls(t, "session/set_config_option")
	last := string(calls[len(calls)-1].Params)
	if !strings.Contains(last, `"value":"gemini-3.8-flash"`) {
		t.Fatalf("the previous model was not put back: %s", last)
	}
}

func TestEnvironmentCAHandling(t *testing.T) {
	if env := Environment([]string{"SSL_CERT_DIR=/certs"}, "/gd", "/t", ""); slices.ContainsFunc(env, func(s string) bool { return strings.HasPrefix(s, "SSL_CERT_FILE=") }) {
		t.Errorf("SSL_CERT_DIR set: %v", env)
	}
	if env := Environment([]string{"gemini_api_key=k"}, "/gd", "/t", ""); slices.Contains(env, "gemini_api_key=k") {
		t.Errorf("env names are matched without case: %v", env)
	}
}

func TestAttachments(t *testing.T) {
	files := map[string][]byte{"a.png": []byte("png"), "b.go": []byte("package x"), "c.pdf": []byte("pdf"), "d.bin": {0, 1}, "e.mp3": []byte("mp3"), "f.txt": {0xff, 0xfe, 0x00}}
	p := &process{image: true, embedded: true}
	var attachments []attachment
	for _, path := range []string{"a.png", "b.go", "c.pdf", "d.bin", "e.mp3", "f.txt"} {
		a, err := nativeAttachment(contract.TurnFile{Path: path}, p, maxTotalBytes)
		if err != nil {
			t.Fatal(err)
		}
		if a.path != "" {
			attachments = append(attachments, a)
		}
	}
	blocks, err := attachmentBlocks(attachments, files)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, b := range blocks {
		kinds = append(kinds, b["type"].(string))
	}
	if !slices.Equal(kinds, []string{"image", "resource", "resource"}) || blocks[2]["resource"].(map[string]any)["blob"] != "cGRm" {
		t.Fatalf("blocks = %v", blocks)
	}
	if _, err := nativeAttachment(contract.TurnFile{Path: "big.png", Bytes: maxImageBytes + 1}, p, maxTotalBytes); err == nil {
		t.Fatal("an image over 10 MiB must fail")
	}
	if a, _ := nativeAttachment(contract.TurnFile{Path: "a.png"}, &process{}, maxTotalBytes); a.path != "" {
		t.Fatal("no image capability: path only")
	}
	files["a.png"] = make([]byte, maxImageBytes+1)
	if _, err := attachmentBlocks(attachments, files); err == nil {
		t.Fatal("actual bytes must also fit")
	}
}

func TestToolSummaryIsStrippedAtAnyDepth(t *testing.T) {
	got := stripSummary(map[string]any{"toolSummary": "x", "a": map[string]any{"toolSummary": "y", "b": []any{map[string]any{"toolSummary": "z", "k": 1}}}})
	data, _ := json.Marshal(got)
	if strings.Contains(string(data), "toolSummary") {
		t.Fatal(string(data))
	}
}

func TestCompactOnlyWhenAdvertisedAndOver(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	ctx := context.Background()
	start(t, h, "t1", input(1, "say a")) // context 150
	if c, err := h.Compact(ctx, 1000); err != nil || c.Compacted {
		t.Fatalf("under the size: %+v %v", c, err)
	}
	c, err := h.Compact(ctx, 100)
	if err != nil || !c.Compacted || c.TokensBefore != 150 || c.TokensAfter != 1000 {
		t.Fatalf("compact = %+v %v", c, err)
	}
	h2, _, _ := open(t, map[string]string{"FAKE_AGY_NO_COMPACT": "1"}, nil)
	start(t, h2, "t1", input(1, "say a"))
	if c, err := h2.Compact(ctx, 1); err != nil || c.Compacted {
		t.Fatalf("not advertised: %+v %v", c, err)
	}
}

func TestNewConversationStartsANewSessionAndMirror(t *testing.T) {
	h, r, c := open(t, nil, nil)
	ctx := context.Background()
	if err := h.NewConversation(ctx); err != nil || len(r.calls(t, "session/new")) != 1 {
		t.Fatalf("an empty conversation stays: %v", err)
	}
	start(t, h, "t1", input(1, "say a"))
	if err := h.NewConversation(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.calls(t, "session/new")) != 2 || h.SessionFile() != filepath.Join(c.SessionDir, "agy-2.jsonl") {
		t.Fatalf("file = %s", h.SessionFile())
	}
	if ok, _ := h.Delivered(ctx, 1); ok {
		t.Fatal("the new conversation has no deliveries")
	}
}

func TestSilentTurnIsEnded(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	h.promptInactivity, h.watchEvery = 100*time.Millisecond, 20*time.Millisecond
	_, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "stubborn")}, func() {})
	if !errors.Is(err, errInactive) {
		t.Fatalf("err = %v", err)
	}
}

func TestCloseEndsTheProcessAndDone(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	h.Close()
	select {
	case <-h.Done():
	default:
		t.Fatal("Done is open after Close")
	}
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "say a")}, func() {}); err == nil {
		t.Fatal("a closed harness started a turn")
	}
}

func TestEnvironmentFollowsT3(t *testing.T) {
	env := Environment([]string{"HOME=/h", "PATH=/p", "GEMINI_API_KEY=k", "GOOGLE_API_KEY=k", "BROWSER=b", "TMPDIR=/t", "KEEP=1"}, "/gd", "/tmp/x", "")
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"HOME=/h", "PATH=/p", "KEEP=1", "GEMINI_HOME=/gd", "AGY_ACP_FORCE_FILE_STORAGE=1", "AGY_CLI_DISABLE_AUTO_UPDATE=true",
		"PYTHONUNBUFFERED=1", "TMPDIR=/tmp/x", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0", "BROWSER=" + browserCommand} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("missing %s in %v", want, env)
		}
	}
	for _, bad := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "BROWSER=b", "TMPDIR=/t\n"} {
		if strings.Contains(joined, bad) {
			t.Errorf("%s was kept", bad)
		}
	}
	// The host's SSH_CONNECTION wins over the fake one (ASUP:230-234).
	if env := Environment([]string{"SSH_CONNECTION=1 2 3 4"}, "/gd", "/tmp/x", ""); !slices.Contains(env, "SSH_CONNECTION=1 2 3 4") || slices.Contains(env, "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0") {
		t.Errorf("env = %v", env)
	}
}

func TestClassify(t *testing.T) {
	now := time.Now()
	body := "{\n  \"error\": {\"code\": 403, \"status\": \"PERMISSION_DENIED\", \"details\": [{\"reason\": \"VALIDATION_REQUIRED\", \"domain\": \"cloudcode-pa.googleapis.com\", \"metadata\": {\"validation_url\": \"https://accounts.google.com/signin/continue?a=b\"}}]}}"
	cases := []struct {
		text    string
		cause   contract.FailureCause // empty: not an error
		message string
		retry   time.Duration
	}{
		{"Error 429, Message: Resource exhausted. Resets in 4m42s., Status: RESOURCE_EXHAUSTED", contract.CauseModelFailed, "Resource exhausted. Resets in 4m42s.", 282 * time.Second},
		{"RESOURCE_EXHAUSTED (code 429): too many requests retryDelay:3.5s ]", contract.CauseModelFailed, "too many requests retryDelay:3.5s ]", 4 * time.Second},
		{"Agent error:\nError 429, Message: out [reason:QUOTA_EXHAUSTED quotaResetDelay:1h2m3s ], Status: RESOURCE_EXHAUSTED", contract.CauseModelFailed, "", time.Hour + 3*time.Second + 2*time.Minute},
		{"Error 429, Message: out [quotaResetTimeStamp:" + now.Add(90*time.Second).UTC().Format(time.RFC3339) + " ], Status: RESOURCE_EXHAUSTED", contract.CauseModelFailed, "", 90 * time.Second},
		{`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"4m42s"}}]}}`, contract.CauseModelFailed, "You have reached your Antigravity quota for this period.", 4*time.Minute + 42*time.Second},
		{`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":"` + now.Add(120*time.Second).UTC().Format(time.RFC3339) + `"}}]}}`, contract.CauseModelFailed, "You have reached your Antigravity quota for this period.", 120 * time.Second},
		{`Error 429, Message: too many requests {"retryDelay": "12s"}, Status: RESOURCE_EXHAUSTED`, contract.CauseModelFailed, "", 12 * time.Second},
		{"Error 500, Message: backend, Status: INTERNAL", contract.CauseHarnessFailed, "backend", 0},
		// Not retried: Google's own message, shown as it is (no ban-specific handling, as in T3).
		{"Error 403, Message: denied, Status: PERMISSION_DENIED", contract.CauseHarnessFailed, "denied", 0},
		{"Error 403, Message: restricted (TOS_VIOLATION), Status: PERMISSION_DENIED", contract.CauseHarnessFailed, "restricted (TOS_VIOLATION)", 0},
		{"Error 403, Message: SUBSCRIPTION_REQUIRED, Status: PERMISSION_DENIED", contract.CauseHarnessFailed, "SUBSCRIPTION_REQUIRED", 0},
		{"Error 404, Message: no such model, Status: NOT_FOUND", contract.CauseHarnessFailed, "no such model", 0},
		{strings.Replace(body, `"reason"`, `"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason"`, 1), contract.CauseHarnessFailed, "Verify your Google account, then retry this turn. https://accounts.google.com/signin/continue?a=b", 0},
		{"nothing of the shapes", "", "", 0},
		{"TOS_VIOLATION", "", "", 0},
		// A 404 is retried only once the model had answered.
		{"Error 404, Message: gone, Status: NOT_FOUND", contract.CauseHarnessFailed, "gone", 0},
	}
	for _, c := range cases {
		f := classify(c.text, now, false)
		switch {
		case f == nil && c.cause != "":
			t.Errorf("%.60q not classified", c.text)
		case f != nil && c.cause == "":
			t.Errorf("%.60q taken for an error: %+v", c.text, f)
		case f != nil && (f.cause != c.cause || (c.message != "" && f.message != c.message) ||
			time.Duration(f.retryAfter)*time.Second < c.retry-2*time.Second || time.Duration(f.retryAfter)*time.Second > c.retry+2*time.Second):
			t.Errorf("%.60q = %+v", c.text, f)
		}
	}
}

func TestUsageLimitResets(t *testing.T) {
	now := time.Now()
	for text, want := range map[string]struct {
		cause   contract.FailureCause
		seconds int64
	}{
		"Error 429, Message: out [reason:QUOTA_EXHAUSTED quotaResetDelay:72h ], Status: RESOURCE_EXHAUSTED": {contract.CauseModelFailed, 72 * 3600},
		"Error 429, Message: out, Status: RESOURCE_EXHAUSTED":                                               {contract.CauseHarnessFailed, 0}, // no reset: no ladder
		"Error 429, Message: out [quotaResetDelay:1000h ], Status: RESOURCE_EXHAUSTED":                      {contract.CauseHarnessFailed, 0}, // beyond the bound
		"Error 503, Message: down, Status: UNAVAILABLE":                                                     {contract.CauseHarnessFailed, 0},
	} {
		f := classify(text, now, false)
		if f == nil || f.cause != want.cause || f.retryAfter != want.seconds {
			t.Errorf("%q = %+v", text, f)
		}
	}
	if f := classify("Error 429, Message: x [quotaResetDelay:100h], Status: RESOURCE_EXHAUSTED", now, false); f != nil && f.retryAfter > contract.MaxModelQuotaResetSeconds {
		t.Error("over the bound")
	}
}

func TestAFailedTurnIsNeverRecoveredAsCompleted(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res := start(t, h, "t1", input(1, "quota"))
	if res.Outcome != contract.TurnFailed {
		t.Fatalf("quota = %+v", res)
	}
	// The retry wake reuses the delivery id: whatever text came before the failure, the turn is not finished.
	if _, settled, err := h.Recover("t1", []contract.TurnInput{input(1, "quota")}); err != nil || settled {
		t.Fatalf("recover settled a failed turn: %v %v", settled, err)
	}
	if res, err := h.Continue(context.Background(), "t1", func() {}); err != nil || res.Outcome != contract.TurnCompleted {
		t.Fatalf("continue = %+v %v", res, err)
	}
	prompts := r.prompts(t)
	if last := prompts[len(prompts)-1]; !strings.Contains(strings.Join(last, "\n"), "Continue where you left off.") {
		t.Fatalf("prompts = %q", prompts)
	}
	data, _ := os.ReadFile(h.SessionFile())
	if !strings.Contains(string(data), `"stopReason":"error"`) {
		t.Fatal("the failure is not in the mirror")
	}
}

func TestAStoppedTurnIsRecoveredAsStopped(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, _ := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "hold")}, func() {})
		done <- res
	}()
	eventually(t, "the prompt", func() bool { d, _ := h.Delivered(context.Background(), 1); return d })
	if err := h.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.Outcome != contract.TurnStopped {
		t.Fatalf("res = %+v", res)
	}
	if res, settled, _ := h.Recover("t1", []contract.TurnInput{input(1, "hold")}); !settled || res.Outcome != contract.TurnStopped {
		t.Fatalf("recover = %+v %v", res, settled)
	}
}

func TestAbortWithNoTurnCancelsTheSession(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "say hi"))
	for range 2 {
		if err := h.Abort(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "session/cancel", func() bool { return len(r.calls(t, "session/cancel")) == 2 })
}

func TestCompactSendsNoPromptAfterALimit(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "quota"))
	if got, err := h.Compact(context.Background(), -1); err != nil || got.Compacted {
		t.Fatalf("compact = %+v %v", got, err)
	}
	for _, p := range r.prompts(t) {
		if strings.Contains(strings.Join(p, ""), "/compact") {
			t.Fatal("a /compact prompt went to Google after a limit")
		}
	}
}

func TestFailureTextIsRedactedAsT3Does(t *testing.T) {
	got := safeMessage("bad \x01 call https://user:pw@example.com/p?token=abc#f, Bearer abc.def api_key=sk-12345678901234567890 done")
	for _, bad := range []string{"pw", "token=abc", "abc.def", "12345678901234567890", "\x01"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q kept in %q", bad, got)
		}
	}
	if !strings.Contains(got, "https://example.com/p,") {
		t.Errorf("url = %q", got)
	}
	if url, ok := validationRequired(`{"error": {"code": 403, "status": "PERMISSION_DENIED", "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "VALIDATION_REQUIRED", "domain": "cloudcode-pa.googleapis.com", "metadata": {"validation_url": "https://evil.example/signin/continue?a=b"}}]}}`); !ok || googleVerificationURL.MatchString(url) {
		t.Errorf("a URL that is not Google's was accepted: %q", url)
	}
	if f := classify(`{"error": {"code": 403, "status": "PERMISSION_DENIED", "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "VALIDATION_REQUIRED", "domain": "cloudcode-pa.googleapis.com", "metadata": {"validation_url": "https://evil.example/signin/continue?a=b"}}]}}`, time.Now(), false); f == nil || strings.Contains(f.message, "evil") {
		t.Errorf("failure = %+v", f)
	}
}

func TestBrowserCommandOpensNothing(t *testing.T) {
	out, err := exec.Command("sh", "-c", strings.Replace(browserCommand, "%s", "https://example.invalid/x", 1)).CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("browser command = %q %v", out, err)
	}
}

func TestALaunchStaysTrackedUntilItsChildrenAreIdle(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	h.watchEvery = 20 * time.Millisecond
	brain := filepath.Join(h.cfg.GeminiDir, "antigravity-acp", "brain")
	write := func(session, rel, data string) {
		path := filepath.Join(brain, session, ".system_generated", rel)
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("fake-session-1", "subagents/child-1.json", `{"conversationId":"child-1","state":"SUBAGENT_STATE_RUNNING"}`)
	write("child-1", "messages/m.json", `{"sender":"fake-session-1","sourceMetadata":{"tool":{"conversationId":"fake-session-1","toolCall":{"id":"call_9","name":"invoke_subagent"}}}}`)
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, _ := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "launch")}, func() {})
		done <- res
	}()
	// The launch call completed, but its child works: the turn is held.
	select {
	case res := <-done:
		t.Fatalf("the turn ended with a child at work: %+v", res)
	case <-time.After(500 * time.Millisecond):
	}
	// The child's report reaches the parent's inbox: the turn ends.
	write("fake-session-1", "messages/r.json", `{"sender":"child-1"}`)
	select {
	case res := <-done:
		if res.Outcome != contract.TurnCompleted {
			t.Fatalf("res = %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the turn was not released by the child's report")
	}
}

func TestActivityWithNoTurnIsMirrored(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "late"))
	eventually(t, "the late reply in the mirror", func() bool {
		data, _ := os.ReadFile(h.SessionFile())
		return strings.Contains(string(data), "late reply")
	})
}

func TestAnOverlappingSteerCarriesOnlyWhatIsNew(t *testing.T) {
	h, _, _ := open(t, nil, func(c *Config) { c.Instructions = "be brief" })
	ctx := context.Background()
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "ship it"}})
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	tn := &turn{}
	first, _, _, _, err := h.promptBlocks(tn, []contract.TurnInput{input(1, "go")}, p, h.sessionID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustJSON(first)), "be brief") || !strings.Contains(string(mustJSON(first)), "dyna_todos") || !strings.Contains(string(mustJSON(first)), "runtime_info") {
		t.Fatalf("first = %s", mustJSON(first))
	}
	// The first prompt is still in flight: the steer repeats nothing it offered, and carries no instructions or runtime info.
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "ship it"}, {Key: "dyna_time", Text: "noon"}})
	steer, _, _, _, err := h.promptBlocks(tn, []contract.TurnInput{input(2, "also")}, p, h.sessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	got := string(mustJSON(steer))
	if strings.Contains(got, "be brief") || strings.Contains(got, "runtime_info") || strings.Contains(got, "dyna_todos") || !strings.Contains(got, "dyna_time") || !strings.Contains(got, "also") {
		t.Fatalf("steer = %s", got)
	}
}

func mustJSON(v any) []byte {
	data, _ := json.Marshal(v)
	return data
}

func answerOf(t *testing.T, r *rig, id string) string {
	t.Helper()
	got := ""
	for _, m := range r.messages(t) {
		if string(m.ID) == `"`+id+`"` && len(m.Result) > 0 {
			got = string(m.Result)
		}
	}
	return got
}

func TestDetachedOutputAfterAFailureDoesNotCompleteTheTurn(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	res := start(t, h, "t1", input(1, "quotalate"))
	if res.Outcome != contract.TurnFailed {
		t.Fatalf("res = %+v", res)
	}
	eventually(t, "the detached reply in the mirror", func() bool {
		data, _ := os.ReadFile(h.SessionFile())
		return strings.Contains(string(data), "detached reply")
	})
	// The retry wake reuses the delivery id: the reply agy streamed on its own is no answer to it.
	if _, settled, err := h.Recover("t1", []contract.TurnInput{input(1, "quotalate")}); err != nil || settled {
		t.Fatalf("recover took detached output for the answer: %v %v", settled, err)
	}
	if res, err := h.Continue(context.Background(), "t1", func() {}); err != nil || res.Outcome != contract.TurnCompleted {
		t.Fatalf("continue = %+v %v", res, err)
	}
	prompts := r.prompts(t)
	if last := prompts[len(prompts)-1]; !strings.Contains(strings.Join(last, "\n"), "Continue where you left off.") {
		t.Fatalf("prompts = %q", prompts)
	}
}

func TestStopQuarantinesWhatAgyDoesOnItsOwn(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	// A request that comes while the aborted turn settles is cancelled, not approved.
	done := make(chan contract.TurnEnded, 1)
	go func() {
		res, _ := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "holdperm")}, func() {})
		done <- res
	}()
	eventually(t, "the prompt", func() bool { d, _ := h.Delivered(context.Background(), 1); return d })
	if err := h.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	eventually(t, "the cancelled answer", func() bool { return strings.Contains(answerOf(t, r, "perm-aborting"), `"cancelled"`) })
	// After it settled, still quarantined: cancelled.
	start(t, h, "t2", input(2, "permlate"))
	if err := h.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the cancelled answer", func() bool { return strings.Contains(answerOf(t, r, "perm-late"), `"cancelled"`) })
	// A request in a running turn is allowed, after the next Start lifted the quarantine.
	start(t, h, "t3", input(3, "tool"))
	eventually(t, "the allowed answer", func() bool { return strings.Contains(answerOf(t, r, "perm-ls"), `"selected"`) })
}

func TestAgysQuestionsAreAnsweredCancelled(t *testing.T) {
	h, r, _ := open(t, nil, nil)
	start(t, h, "t1", input(1, "elicit"))
	for id, want := range map[string]string{
		"elicit-form":   `{"action":"cancel"}`,
		"elicit-legacy": `{"action":{"action":"cancel"}}`,
		"elicit-url":    `{"action":"decline"}`,
		"perm-question": `{"outcome":{"outcome":"cancelled"}}`,
	} {
		eventually(t, id+" answered "+want, func() bool { return answerOf(t, r, id) == want })
	}
	if p := r.prompts(t); !strings.Contains(strings.Join(p[0], "\n"), "dyna question ask") {
		t.Errorf("the instructions do not name the question tool: %q", p[0])
	}
}

func TestAnOlderPromptsLateCommitDoesNotOverwriteANewerOne(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	ctx := context.Background()
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "v1"}})
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	tn := &turn{}
	_, _, commitA, _, err := h.promptBlocks(tn, []contract.TurnInput{input(1, "go")}, p, h.sessionID, false)
	if err != nil {
		t.Fatal(err)
	}
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: "dyna_todos", Text: "v2"}})
	_, _, commitB, _, err := h.promptBlocks(tn, []contract.TurnInput{input(2, "also")}, p, h.sessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	// The steer is answered first, and the first prompt's response comes after it.
	h.mu.Lock()
	commitB(false)
	commitA(false)
	got := h.told.context["dyna_todos"]
	h.mu.Unlock()
	if got != "<dyna_todos>\nv2\n</dyna_todos>" {
		t.Fatalf("told dyna_todos = %q, want v2", got)
	}
}

func TestAnswerArrivingBeforeTheInputsAreRecordedIsWrittenAfterThem(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	tn := &turn{recording: 1}
	h.mu.Lock()
	tn.write(h, map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "early answer"}}})
	h.mu.Unlock()
	if data, _ := os.ReadFile(h.SessionFile()); strings.Contains(string(data), "early answer") {
		t.Fatal("the answer was written before the inputs")
	}
	if err := h.recordInputs([]contract.TurnInput{input(1, "go")}); err != nil {
		t.Fatal(err)
	}
	h.recorded(tn)
	data, _ := os.ReadFile(h.SessionFile())
	if u, a := strings.Index(string(data), `"go"`), strings.Index(string(data), "early answer"); u < 0 || a < u {
		t.Fatalf("mirror = %s", data)
	}
}

func TestEnvironmentRoutesThroughTheProxyAndDropsTheHostsOwn(t *testing.T) {
	env := Environment([]string{"HOME=/h", "HTTPS_PROXY=http://other:1", "https_proxy=http://other:1", "ALL_PROXY=x", "NO_PROXY=google.com", "KEEP=1"}, "/gd", "/t", "127.0.0.1:7782")
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:7782", "https_proxy=http://127.0.0.1:7782", "HTTP_PROXY=http://127.0.0.1:7782", "http_proxy=http://127.0.0.1:7782", "NO_PROXY=127.0.0.1,localhost,::1", "no_proxy=127.0.0.1,localhost,::1", "KEEP=1"} {
		if !strings.Contains(joined, "\n"+want+"\n") {
			t.Errorf("missing %s in %v", want, env)
		}
	}
	for _, bad := range []string{"other:1", "ALL_PROXY", "google.com"} {
		if strings.Contains(joined, bad) {
			t.Errorf("%s was kept in %v", bad, env)
		}
	}
	// With no proxy, the host's own settings stand and none is added.
	if env := Environment([]string{"HTTPS_PROXY=http://other:1"}, "/gd", "/t", ""); !slices.Contains(env, "HTTPS_PROXY=http://other:1") || slices.Contains(env, "NO_PROXY=127.0.0.1,localhost,::1") {
		t.Errorf("env = %v", env)
	}
}

func TestSeparateAssistantSegmentsKeepParagraphBreaks(t *testing.T) {
	h, _, _ := open(t, nil, func(c *Config) { c.CollectClosingTexts = true })

	// Text -> thought -> text without a tool call keeps a paragraph break in Final, transcript, and Recover.
	res := start(t, h, "t1", input(1, "twopart"))
	if res.Final != "First part!\n\nSecond part." || !slices.Equal(res.ClosingTexts, []string{res.Final}) {
		t.Fatalf("twopart Final = %q", res.Final)
	}
	if rec, settled, err := h.Recover("t1", []contract.TurnInput{input(1, "twopart")}); err != nil || !settled || rec.Final != "First part!\n\nSecond part." {
		t.Fatalf("twopart Recover = %+v %v %v", rec, settled, err)
	}
	file, err := os.Open(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	items, _, _, err := pig.ReadTranscript(file, map[contract.DeliverySeq]contract.TurnID{1: "t1"}, "agy", "", 0, 50)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Kind != contract.TranscriptText || items[0].Text != "First part!" ||
		items[1].Kind != contract.TranscriptThinking || items[2].Kind != contract.TranscriptText || items[2].Text != "Second part." {
		t.Fatalf("twopart items = %+v", items)
	}

	// Text -> usage_update -> text (two replies in one turn) keeps a paragraph break in Final, transcript, and Recover.
	res = start(t, h, "t2", input(2, "tworeply"))
	want := "...cut Live Vulkan Boot Test #3!\n\nWatching PR #1870 CI."
	if res.Final != want || !slices.Equal(res.ClosingTexts, strings.Split(want, "\n\n")) {
		t.Fatalf("tworeply Final = %q, replies = %q", res.Final, res.ClosingTexts)
	}
	if rec, settled, err := h.Recover("t2", []contract.TurnInput{input(2, "tworeply")}); err != nil || !settled || rec.Final != want {
		t.Fatalf("tworeply Recover = %+v %v %v", rec, settled, err)
	}
	file, err = os.Open(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	items, _, _, err = pig.ReadTranscript(file, map[contract.DeliverySeq]contract.TurnID{2: "t2"}, "agy", "", 0, 50)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Text != "...cut Live Vulkan Boot Test #3!" || items[1].Text != "Watching PR #1870 CI." {
		t.Fatalf("tworeply items = %+v", items)
	}

	// Working text followed by usage_update and a tool_call is still discarded from Final.
	res = start(t, h, "t3", input(3, "toolusage"))
	if res.Final != "tool done" || !slices.Equal(res.ClosingTexts, []string{"tool done"}) {
		t.Fatalf("toolusage Final = %q, replies = %q", res.Final, res.ClosingTexts)
	}

	// Mid-reply steer does not split an in-flight reply and separates the steered reply after usage_update.
	running := make(chan struct{})
	done := make(chan contract.TurnEnded, 1)
	go func() {
		r, _ := h.Start(context.Background(), "t4", []contract.TurnInput{input(4, "midsteer")}, func() { close(running) })
		done <- r
	}()
	<-running
	eventually(t, "first chunk before steer", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.turn != nil && h.turn.cur == "Hello "
	})
	if err := h.Steer(context.Background(), input(5, "quiet steer")); err != nil {
		t.Fatal(err)
	}
	res = <-done
	if res.Final != "Hello world!\n\nGot it." {
		t.Fatalf("midsteer Final = %q, want %q", res.Final, "Hello world!\n\nGot it.")
	}
}

func TestExecuteNonZeroExitIsRecordedAsFailed(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	var mu sync.Mutex
	var finished []contract.ToolFinished
	h.Finished = func(_ contract.TurnID, f contract.ToolFinished) {
		mu.Lock()
		finished = append(finished, f)
		mu.Unlock()
	}
	res := start(t, h, "t1", input(1, "toolfail"))
	if res.Outcome != contract.TurnCompleted || res.Final != "failed" {
		t.Fatalf("result = %+v", res)
	}
	mu.Lock()
	if len(finished) != 1 || !finished[0].Failed {
		t.Fatalf("finished = %+v, want Failed=true", finished)
	}
	mu.Unlock()
	file, err := os.Open(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	items, _, _, err := pig.ReadTranscript(file, map[contract.DeliverySeq]contract.TurnID{1: "t1"}, "agy", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Kind != contract.TranscriptTool || !items[0].Failed || items[0].Output != "exit 1\n" {
		t.Fatalf("items = %+v", items)
	}
}

func TestToolUpdateUnwrapsMCPCalls(t *testing.T) {
	mirror := filepath.Join(t.TempDir(), "agy-1.jsonl")
	h := &Harness{
		cfg: Config{
			MCPServers: []MCPServer{
				{Name: "dyna"},
				{Name: "sandbox"},
				{Name: "github"},
			},
		},
		mirror: mirror,
		nonce:  1,
	}
	if err := h.recordInputs([]contract.TurnInput{input(1, "run tools")}); err != nil {
		t.Fatal(err)
	}
	var labels []string
	tr := &turn{
		id:    "t1",
		calls: map[string]*call{},
		idled: map[string]bool{},
		wake:  make(chan struct{}, 1),
		activity: func(_ contract.TurnID, kind contract.ActivityKind, label string) {
			if kind == contract.ActivityTool {
				labels = append(labels, label)
			}
		},
	}

	cases := []struct {
		id         string
		name       string
		title      string
		input      string
		wantTool   string
		wantLabel  string
		wantArgKey string
		wantArgVal string
	}{
		{
			id:         "c1",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"sandbox","ToolName":"bash","Arguments":{"command":"git status","toolSummary":"Check status"},"toolSummary":"Outer"}`,
			wantTool:   "bash",
			wantLabel:  "bash git status",
			wantArgKey: "command",
			wantArgVal: "git status",
		},
		{
			id:         "c2",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"sandbox","ToolName":"read","Arguments":{"path":"/box/work/next/harness/agy/turn.go"}}`,
			wantTool:   "read",
			wantLabel:  "read turn.go",
			wantArgKey: "path",
			wantArgVal: "/box/work/next/harness/agy/turn.go",
		},
		{
			id:         "c3",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"sandbox","ToolName":"write","Arguments":{"path":"/box/work/out.txt","content":"hi"}}`,
			wantTool:   "write",
			wantLabel:  "write out.txt",
			wantArgKey: "path",
			wantArgVal: "/box/work/out.txt",
		},
		{
			id:         "c4",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"sandbox","ToolName":"edit","Arguments":{"path":"/box/work/a.go"}}`,
			wantTool:   "edit",
			wantLabel:  "edit a.go",
			wantArgKey: "path",
			wantArgVal: "/box/work/a.go",
		},
		{
			id:         "c5",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"sandbox","ToolName":"job","Arguments":{"action":"status","job":"job_42"}}`,
			wantTool:   "job",
			wantLabel:  "job job_42",
			wantArgKey: "job",
			wantArgVal: "job_42",
		},
		{
			id:         "c6",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"dyna","ToolName":"post","Arguments":{"text":"hello"}}`,
			wantTool:   "mcp__dyna__post",
			wantLabel:  "mcp__dyna__post",
			wantArgKey: "text",
			wantArgVal: "hello",
		},
		{
			id:         "c7",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"dyna","ToolName":"session","Arguments":{"action":"list"}}`,
			wantTool:   "mcp__dyna__session",
			wantLabel:  "mcp__dyna__session",
			wantArgKey: "action",
			wantArgVal: "list",
		},
		{
			id:         "c8",
			name:       "call_mcp_tool",
			title:      "Call mcp tool",
			input:      `{"ServerName":"github","ToolName":"issue_read","Arguments":{"owner":"resident-labs","repo":"dyna"}}`,
			wantTool:   "mcp__github__issue_read",
			wantLabel:  "mcp__github__issue_read",
			wantArgKey: "repo",
			wantArgVal: "dyna",
		},
		{
			id:         "c9",
			name:       "mcp_sandbox_bash",
			title:      "mcp_sandbox_bash",
			input:      `{"command":"ls","host":"hermeslab"}`,
			wantTool:   "bash",
			wantLabel:  "bash on hermeslab: ls",
			wantArgKey: "command",
			wantArgVal: "ls",
		},
		{
			id:         "c10",
			name:       "mcp_dyna_question",
			title:      "mcp_dyna_question",
			input:      `{"prompt":"which cache?"}`,
			wantTool:   "mcp__dyna__question",
			wantLabel:  "mcp__dyna__question",
			wantArgKey: "prompt",
			wantArgVal: "which cache?",
		},
		{
			id:         "c11",
			name:       "search_web",
			title:      "Search web",
			input:      `{"query":"golang"}`,
			wantTool:   "search_web",
			wantLabel:  "search_web Search web",
			wantArgKey: "query",
			wantArgVal: "golang",
		},
	}

	for _, tc := range cases {
		h.toolUpdate(tr, tc.id, tc.name, tc.title, "other", "in_progress", json.RawMessage(tc.input), nil, nil)
		h.toolUpdate(tr, tc.id, tc.name, tc.title, "other", "completed", nil, json.RawMessage(`{"output":"ok"}`), nil)
	}
	if tr.err != nil {
		t.Fatalf("turn err = %v", tr.err)
	}
	if len(labels) != len(cases) {
		t.Fatalf("labels len = %d, want %d: %v", len(labels), len(cases), labels)
	}
	for i, tc := range cases {
		if labels[i] != tc.wantLabel {
			t.Errorf("%s: activity label = %q, want %q", tc.id, labels[i], tc.wantLabel)
		}
	}

	// Verify PiG transcript reader output matches PiG's format.
	file, err := os.Open(mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	items, _, _, err := pig.ReadTranscript(file, map[contract.DeliverySeq]contract.TurnID{1: "t1"}, "agy", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != len(cases) {
		t.Fatalf("transcript items = %d, want %d", len(items), len(cases))
	}
	for i, tc := range cases {
		item := items[i]
		if item.Kind != contract.TranscriptTool || item.Tool != tc.wantTool || item.Output != "ok" || item.Ended == nil {
			t.Errorf("%s: item = %+v, want tool %q with output ok", tc.id, item, tc.wantTool)
		}
		if strings.Contains(item.Arguments, "ServerName") || strings.Contains(item.Arguments, "ToolName") || strings.Contains(item.Arguments, "toolSummary") {
			t.Errorf("%s: wrapper/summary leaked into arguments: %s", tc.id, item.Arguments)
		}
		var gotArgs map[string]any
		if err := json.Unmarshal([]byte(item.Arguments), &gotArgs); err != nil {
			t.Errorf("%s: unmarshal arguments %q: %v", tc.id, item.Arguments, err)
			continue
		}
		if gotArgs[tc.wantArgKey] != tc.wantArgVal {
			t.Errorf("%s: arguments[%q] = %v, want %q (all: %s)", tc.id, tc.wantArgKey, gotArgs[tc.wantArgKey], tc.wantArgVal, item.Arguments)
		}
	}

	// Verify toolResult entries in the mirror also record the unwrapped toolName.
	raw, err := os.ReadFile(mirror)
	if err != nil {
		t.Fatal(err)
	}
	resultNames := map[string]string{}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var entry struct {
			Message struct {
				Role       string `json:"role"`
				ToolCallID string `json:"toolCallId"`
				ToolName   string `json:"toolName"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Message.Role == "toolResult" {
			resultNames[entry.Message.ToolCallID] = entry.Message.ToolName
		}
	}
	for _, tc := range cases {
		if got := resultNames[tc.id]; got != tc.wantTool {
			t.Errorf("%s: toolResult.toolName = %q, want %q", tc.id, got, tc.wantTool)
		}
	}
}

func writeTestAgyToken(t *testing.T, dir, content string) {
	t.Helper()
	appDir := filepath.Join(dir, "antigravity-acp")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "antigravity-oauth-token"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Simulates an existing agy session refreshing from the legacy shared /opt/agy/account mount to an isolated per-box
// GeminiDir: the shared account folder stays read-only, the token is copied into the box state dir, session/resume fails
// for the old native session id and hands off the mirror history into a new native session under the box state dir, and
// a later reopen resumes that new native session without another handoff.
func TestExistingSessionMovesToPerBoxGeminiDirViaHandoff(t *testing.T) {
	accountDir := t.TempDir()
	writeTestAgyToken(t, accountDir, "TOKEN-SHARED-ACCOUNT")
	sessions := t.TempDir()

	// 1. Legacy run: GeminiDir pointed directly at the shared account folder.
	h1, _, _ := open(t, nil, func(c *Config) {
		c.GeminiDir = accountDir
		c.SessionDir = sessions
	})
	first, err := h1.Start(context.Background(), "t1", []contract.TurnInput{{Delivery: 1, Text: "say before isolation"}}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if first.Final != "before isolation" {
		t.Fatalf("first turn final = %q", first.Final)
	}
	meta1, err := readMeta(sessions)
	if err != nil || meta1.SessionID == "" {
		t.Fatalf("legacy meta = %+v, err = %v", meta1, err)
	}
	h1.Close()

	// Lock the shared account folder read-only, matching the production :ro mount.
	appDir := filepath.Join(accountDir, "antigravity-acp")
	if err := os.Chmod(filepath.Join(appDir, "antigravity-oauth-token"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(appDir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(accountDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(accountDir, 0o700)
		_ = os.Chmod(appDir, 0o700)
		_ = os.Chmod(filepath.Join(appDir, "antigravity-oauth-token"), 0o600)
	})

	// 2. Post-upgrade reopen: fresh per-box GeminiDir with AccountDir mounted read-only; old native session is absent there.
	stateDir := t.TempDir()
	h2, r2, _ := open(t, map[string]string{"FAKE_AGY_MISSING": meta1.SessionID}, func(c *Config) {
		c.GeminiDir = stateDir
		c.AccountDir = accountDir
		c.SessionDir = sessions
		c.New = false
	})
	copiedToken := filepath.Join(stateDir, "antigravity-acp", "antigravity-oauth-token")
	gotToken, err := os.ReadFile(copiedToken)
	if err != nil || string(gotToken) != "TOKEN-SHARED-ACCOUNT" {
		t.Fatalf("copied token = %q, err = %v", gotToken, err)
	}
	if info, err := os.Stat(copiedToken); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copied token mode = %v, err = %v", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "antigravity-acp", "settings.json")); err != nil {
		t.Fatalf("settings.json missing in state dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "antigravity-acp", "conversations")); err != nil {
		t.Fatalf("conversations dir missing in state dir: %v", err)
	}
	select {
	case msg := <-r2.notices:
		if !strings.Contains(msg, "could not be resumed") {
			t.Fatalf("unexpected notice %q", msg)
		}
	default:
		t.Fatal("expected resume-failed handoff notice")
	}
	second, err := h2.Start(context.Background(), "t2", []contract.TurnInput{{Delivery: 2, Text: "say after isolation"}}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if second.Final != "after isolation" {
		t.Fatalf("second turn final = %q", second.Final)
	}
	if got := lastPrompt(t, r2); !strings.Contains(got, handoff.Recovery) || strings.Contains(got, "before isolation") {
		t.Fatalf("post-upgrade prompt carries no recovery, or replays the conversation before isolation: %s", got)
	}
	meta2, err := readMeta(sessions)
	if err != nil || meta2.SessionID == "" {
		t.Fatalf("post-upgrade meta = %+v, err = %v", meta2, err)
	}
	h2.Close()

	// 3. Subsequent restart against the same per-box stateDir resumes natively without another handoff.
	// Clear FAKE_AGY_MISSING: fakeagent numbers new sessions from fake-session-1 per process, and h2's new session now exists in stateDir.
	h3, r3, _ := open(t, map[string]string{"FAKE_AGY_MISSING": ""}, func(c *Config) {
		c.GeminiDir = stateDir
		c.AccountDir = accountDir
		c.SessionDir = sessions
		c.New = false
	})
	if _, err := h3.Start(context.Background(), "t3", []contract.TurnInput{{Delivery: 3, Text: "say steady state"}}, func() {}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-r3.notices:
		t.Fatalf("unexpected handoff notice on steady-state resume: %q", msg)
	default:
	}
	var resumed bool
	for _, m := range r3.messages(t) {
		if m.Method == "session/resume" {
			resumed = true
		}
	}
	if !resumed {
		t.Fatal("steady-state reopen did not resume natively in per-box stateDir")
	}
}

func TestSyncTokenUpdatesOnRespawnAfterAccountSwap(t *testing.T) {
	accountDir := t.TempDir()
	writeTestAgyToken(t, accountDir, "TOKEN-ACCOUNT-A")
	stateDir := t.TempDir()

	h, _, _ := open(t, nil, func(c *Config) {
		c.GeminiDir = stateDir
		c.AccountDir = accountDir
	})
	tokenPath := filepath.Join(stateDir, "antigravity-acp", "antigravity-oauth-token")
	if got, err := os.ReadFile(tokenPath); err != nil || string(got) != "TOKEN-ACCOUNT-A" {
		t.Fatalf("initial copied token = %q, err = %v", got, err)
	}

	// Simulate `dyna agy use`: kill running agy server and atomically swap the host token file.
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	p.client.Kill()
	tmp := filepath.Join(accountDir, "antigravity-acp", ".swap-tmp")
	if err := os.WriteFile(tmp, []byte("TOKEN-ACCOUNT-B"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(accountDir, "antigravity-acp", "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}

	if _, err := h.Start(context.Background(), "t2", []contract.TurnInput{{Delivery: 2, Text: "say after swap"}}, func() {}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(tokenPath); err != nil || string(got) != "TOKEN-ACCOUNT-B" {
		t.Fatalf("respawned token = %q, err = %v", got, err)
	}
	if info, err := os.Stat(tokenPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("respawned token mode = %v, err = %v", info.Mode(), err)
	}
}

func TestSyncTokenRefusesSymlinksAndBadSizes(t *testing.T) {
	const secret = "TOP-SECRET-TOKEN-VALUE"
	t.Run("symlinked token", func(t *testing.T) {
		account := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(outside, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		appDir := filepath.Join(account, "antigravity-acp")
		if err := os.MkdirAll(appDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(appDir, "antigravity-oauth-token")); err != nil {
			t.Fatal(err)
		}
		err := syncToken(account, t.TempDir())
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("symlinked token err = %v", err)
		}
	})
	t.Run("symlinked app dir", func(t *testing.T) {
		account := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "antigravity-oauth-token"), []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(account, "antigravity-acp")); err != nil {
			t.Fatal(err)
		}
		err := syncToken(account, t.TempDir())
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("symlinked app dir err = %v", err)
		}
	})
	t.Run("empty token", func(t *testing.T) {
		account := t.TempDir()
		writeTestAgyToken(t, account, "")
		if err := syncToken(account, t.TempDir()); err == nil {
			t.Fatal("empty token succeeded")
		}
	})
	t.Run("oversized token", func(t *testing.T) {
		account := t.TempDir()
		writeTestAgyToken(t, account, strings.Repeat("x", maxAgyTokenBytes+1))
		if err := syncToken(account, t.TempDir()); err == nil {
			t.Fatal("oversized token succeeded")
		}
	})
}

// The receipt returns before the image is necessarily on stdin. A user action
// immediately afterwards must still reach the CLI after the image.
func TestSandboxImageBeforeUserSteerOrCancel(t *testing.T) {
	for _, next := range []string{"steer", "cancel"} {
		t.Run(next, func(t *testing.T) {
			h, r, _ := open(t, nil, func(c *Config) { c.MCPServers[0].Name = "sandbox"; c.CancelTimeout = 3 * time.Second })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			started := make(chan struct{})
			done := make(chan contract.TurnEnded, 1)
			go func() {
				res, _ := h.Start(ctx, "t", []contract.TurnInput{input(1, "hold")}, func() { close(started) })
				done <- res
			}()
			<-started
			capture := h.MirrorSandbox()
			send := capture().SendImage
			stopped, stop := context.WithCancel(ctx)
			stop()
			if _, err := send(stopped, "image/png", "eA=="); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled read: %v", err)
			}
			if _, err := send(ctx, "image/png", "eA=="); err != nil {
				t.Fatal(err)
			}
			want := contract.TurnCompleted
			if next == "steer" {
				if err := h.Steer(ctx, input(2, "change course")); err != nil {
					t.Fatal(err)
				}
			} else {
				want = contract.TurnStopped
				if err := h.Abort(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if res := <-done; res.Outcome != want {
				t.Fatalf("result: %+v", res)
			}
			var sent []string
			for _, m := range r.messages(t) {
				switch m.Method {
				case "session/prompt":
					if bytes.Contains(m.Params, []byte(`"type":"image"`)) {
						sent = append(sent, "image")
					} else {
						sent = append(sent, "text")
					}
				case "session/cancel":
					sent = append(sent, "cancel")
				}
			}
			last := "text"
			if next == "cancel" {
				last = "cancel"
			}
			if !slices.Equal(sent, []string{"text", "image", last}) {
				t.Fatalf("wire order: %v", sent)
			}
		})
	}
}

func TestMirroredSandboxLifecycleAndRetry(t *testing.T) {
	var labels []string
	active := &turn{id: "same", open: 1, cur: "before", textClosed: true, calls: map[string]*call{}, activity: func(_ contract.TurnID, _ contract.ActivityKind, label string) { labels = append(labels, label) }}
	h := &Harness{turn: active, mirror: filepath.Join(t.TempDir(), "agy.jsonl")}
	capture := h.MirrorSandbox()
	h.toolUpdate(active, "cli", "call_mcp_tool", "", "other", "in_progress", []byte(`{"ServerName":"sandbox","ToolName":"bash","Arguments":{"command":"ls"}}`), nil, nil)
	request := contract.ToolRequest{Turn: "same", Call: "mcp_one", Tool: "bash", Args: []byte(`{"command":"ls","description":"List files"}`)}
	call := capture()
	if !call.Start(request) || active.openCalls != 1 || !active.answered || active.cur != "" || active.textClosed || active.lastUpdate.IsZero() {
		t.Fatal("sandbox start missed tool lifecycle")
	}
	if h.entries != 1 || len(active.blocks) != 0 {
		t.Fatal("the call waits for its result to be written")
	}
	h.toolUpdate(active, "cli", "", "", "", "completed", nil, nil, nil)
	if active.openCalls != 1 {
		t.Fatal("CLI receipt settled an executor call")
	}
	call.Finish(request, contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "files"}}})
	if active.openCalls != 0 || active.err != nil || len(active.blocks) != 0 || !slices.Equal(labels, []string{"bash List files"}) {
		t.Fatalf("sandbox finish: %v, %v", active.err, labels)
	}
	request.Call = "mcp_late"
	if !call.Start(request) {
		t.Fatal("second call refused")
	}
	// A cancellation can race a result and a retry can reuse the turn ID.
	h.turn = &turn{id: "same", open: 1}
	call.Finish(request, contract.ToolResult{Content: []contract.ToolContent{{Type: "image", Data: "late"}}})
	// The first call with its result, and the second call, which is written when it starts.
	if call.Start(request) || h.entries != 3 || len(h.turn.blocks) != 0 {
		t.Fatal("stale MCP request crossed the retry boundary")
	}
}
