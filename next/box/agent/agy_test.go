package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeagent.EnvVar) != "" {
		fakeagent.Run(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func writeFakeAgyToken(t *testing.T, accountDir string) {
	t.Helper()
	appDir := filepath.Join(accountDir, "antigravity-acp")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "antigravity-oauth-token"), []byte("opaque-test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAgyNeedsItsFiles(t *testing.T) {
	_, err := openAgy(t.Context(), contract.BoxHelloResponse{Harness: contract.HarnessAgy}, "127.0.0.1:7782", "/box/work", t.TempDir(), t.TempDir(), nil, &activity{}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "without its files") {
		t.Fatal(err)
	}
}

// Both room instruction files reach agy's system prompt append exactly once, and nothing is written into the read-only account folder.
func TestAgySessionGetsTheRoomInstructionsOnce(t *testing.T) {
	dir := t.TempDir()
	global, room := filepath.Join(dir, "global.md"), filepath.Join(dir, "room.md")
	if err := os.WriteFile(global, []byte("GLOBAL RULE"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(room, []byte("ROOM RULE"), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "agent.log")
	t.Setenv(fakeagent.EnvVar, "1")
	t.Setenv("FAKE_AGY_LOG", log)
	account := t.TempDir()
	writeFakeAgyToken(t, account)
	if err := os.Chmod(filepath.Join(account, "antigravity-acp"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(account, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(account, 0o700)
		_ = os.Chmod(filepath.Join(account, "antigravity-acp"), 0o700)
	})
	stateDir := t.TempDir()
	hello := contract.BoxHelloResponse{Harness: contract.HarnessAgy, Instructions: "be Dyna", Fresh: true, Agy: &contract.BoxAgy{Binary: exe, GeminiDir: account, Exit: contract.AgyExitPath}, Model: contract.ModelChoice{ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow}}
	h, err := openAgy(t.Context(), hello, "127.0.0.1:7782", t.TempDir(), t.TempDir(), stateDir, []string{global, room, filepath.Join(dir, "missing.md")}, &activity{}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	turn := []contract.TurnInput{{Text: "say hi"}}
	for _, id := range []contract.TurnID{"t1", "t2"} {
		if _, err := h.Start(t.Context(), id, turn, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(log)
	var prompts []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		var m struct {
			Method string `json:"method"`
			Params struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &m) == nil && m.Method == "session/prompt" {
			var text string
			for _, b := range m.Params.Prompt {
				text += b.Text
			}
			prompts = append(prompts, text)
		}
	}
	if len(prompts) != 2 || strings.Contains(prompts[1], "RULE") {
		t.Fatalf("the rules ride on the first prompt only: %q", prompts)
	}
	appended := prompts[0]
	for _, want := range []string{"be Dyna", "GLOBAL RULE", "ROOM RULE", `<project_instructions path="` + global + `">`} {
		if strings.Count(appended, want) != 1 {
			t.Fatalf("%q appears %d times in %q", want, strings.Count(appended, want), appended)
		}
	}
	if _, err := os.Stat(filepath.Join(account, "AGENTS.md")); err == nil {
		t.Fatal("an instruction file was written into the account folder")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "antigravity-acp", "antigravity-oauth-token")); err != nil {
		t.Fatalf("token was not copied into per-box state dir: %v", err)
	}
}

// The retry wake of a quota failure replays the same delivery. It must not report success from the error text agy mirrored as its
// answer: the turn runs again with one new prompt, "Continue where you left off.", and only that answer completes it.
func TestARetryWakeAfterAQuotaFailureSendsOneContinuePrompt(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "agent.log")
	t.Setenv(fakeagent.EnvVar, "1")
	t.Setenv("FAKE_AGY_LOG", log)
	account := t.TempDir()
	writeFakeAgyToken(t, account)
	hello := contract.BoxHelloResponse{Harness: contract.HarnessAgy, Fresh: true, Agy: &contract.BoxAgy{Binary: exe, GeminiDir: account, Exit: contract.AgyExitPath}, Model: contract.ModelChoice{ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow}}
	h, err := openAgy(t.Context(), hello, "127.0.0.1:7782", t.TempDir(), t.TempDir(), t.TempDir(), nil, &activity{}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	sink := &sinkFake{acked: make(map[contract.DeliverySeq]bool), done: make(chan contract.TurnEnded, 4)}
	runner := &Runner{Harness: h, Sink: sink}
	start := func(turn contract.TurnID) contract.TurnEnded {
		t.Helper()
		message := contract.BoxMessage{Body: contract.TurnStart{Turn: turn, Inputs: []contract.TurnInput{{Delivery: 1, Text: "quota"}}}}
		if err := runner.Handle(t.Context(), message); err != nil {
			t.Fatal(err)
		}
		return <-sink.done
	}
	if first := start("t1"); first.Outcome != contract.TurnFailed || first.Cause != contract.CauseModelFailed || first.ModelRetryAfterSeconds == 0 {
		t.Fatalf("the quota failure ended as %+v", first)
	}
	retry := start("t2")
	if retry.Outcome != contract.TurnCompleted {
		t.Fatalf("the retry ended as %+v", retry)
	}
	data, _ := os.ReadFile(log)
	if n := strings.Count(string(data), "Continue where you left off."); n != 1 {
		t.Fatalf("%d continue prompts after the retry wake, want 1", n)
	}
}

func TestOpenAgyRefusesWithoutAnExit(t *testing.T) {
	for name, c := range map[string]struct {
		exit, proxy string
	}{"engine without an exit": {"", "127.0.0.1:7782"}, "no listener": {"/agy-exit/", ""}} {
		hello := contract.BoxHelloResponse{Harness: contract.HarnessAgy, Agy: &contract.BoxAgy{Binary: "/bin/true", GeminiDir: t.TempDir(), Exit: c.exit}}
		if _, err := openAgy(t.Context(), hello, c.proxy, "/box/work", t.TempDir(), t.TempDir(), nil, &activity{}, func(string) {}); err == nil || !strings.Contains(err.Error(), "agy is not started") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAgySetupRefusalParksTheTurnUntilANewWake(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeagent.EnvVar, "1")
	for env, refusal := range map[string]error{"FAKE_AGY_AUTH_FAIL": agy.ErrSignInRequired, "FAKE_AGY_AUTH_SUBSCRIPTION": agy.ErrSubscriptionRequired} {
		t.Run(env, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "agent.log")
			t.Setenv("FAKE_AGY_LOG", log)
			t.Setenv(env, "1")
			account := t.TempDir()
			writeFakeAgyToken(t, account)
			hello := contract.BoxHelloResponse{Harness: contract.HarnessAgy, Agy: &contract.BoxAgy{Binary: exe, GeminiDir: account, Exit: contract.AgyExitPath}, Model: contract.ModelChoice{ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow}}
			var notice string
			h, err := openAgy(t.Context(), hello, "127.0.0.1:7782", t.TempDir(), t.TempDir(), t.TempDir(), nil, &activity{}, func(text string) { notice = text })
			if err != nil || notice != refusal.Error() {
				t.Fatalf("startup notice: %q, error: %v", notice, err)
			}
			defer h.Close()
			sink := &sinkFake{acked: make(map[contract.DeliverySeq]bool), done: make(chan contract.TurnEnded, 1)}
			runner := &Runner{Harness: h, Sink: sink}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			start := func(turn contract.TurnID) {
				t.Helper()
				msg := contract.TurnStart{Turn: turn, Model: hello.Model, Inputs: []contract.TurnInput{{Delivery: 1, Text: "original brief"}}, Conversation: &contract.ConversationStart{Generation: "g", Summary: "earlier work"}}
				if err := runner.Handle(ctx, contract.BoxMessage{Body: msg}); err != nil {
					t.Fatal(err)
				}
			}
			result := func() contract.TurnEnded {
				t.Helper()
				select {
				case got := <-sink.done:
					runner.turns.Wait()
					return got
				case <-ctx.Done():
					t.Fatal("turn did not settle")
					return contract.TurnEnded{}
				}
			}
			// Even after sign-in is fixed, replay and idle traffic must not make a second attempt.
			t.Setenv(env, "")
			for range 2 {
				start("t1")
				if got := result(); got.Turn != "t1" || got.Outcome != contract.TurnFailed || got.Cause != contract.CauseSetupFailed || got.Error != refusal.Error() || got.ModelRetryAfterSeconds != 0 {
					t.Fatalf("refusal: %+v", got)
				}
			}
			if _, err := h.Compact(t.Context(), 0); err != nil {
				t.Fatal(err)
			}
			if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.TurnStop{}}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(log)
			if err != nil || bytes.Count(data, []byte(`"authenticate"`)) != 1 || bytes.Contains(data, []byte(`"session/`)) || h.Generation() != "" || len(sink.acked) != 0 {
				t.Fatalf("setup consumed work or retried: %s %v", data, err)
			}
			// A later attempt may hang in authenticate. The channel still has to receive Stop.
			t.Setenv("FAKE_AGY_STALL_AUTH", "1")
			start("t2")
			waitFor(t, "second authentication attempt", func() bool {
				data, err := os.ReadFile(log)
				return err == nil && bytes.Count(data, []byte(`"authenticate"`)) == 2
			})
			start("t2") // replay while connecting
			if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "t2"}}); err != nil {
				t.Fatal(err)
			}
			if got := result(); got.Outcome != contract.TurnStopped || got.Cause != contract.CauseNotStarted || h.Generation() != "" || len(sink.acked) != 0 {
				t.Fatalf("stopped setup: %+v, receipts: %v", got, sink.acked)
			}
			t.Setenv("FAKE_AGY_STALL_AUTH", "")
			start("t3")
			if got := result(); got.Outcome != contract.TurnCompleted || !sink.acked[1] {
				t.Fatalf("new wake: %+v, receipts: %v", got, sink.acked)
			}
			data, err = os.ReadFile(log)
			if err != nil || bytes.Count(data, []byte(`"authenticate"`)) != 3 || bytes.Count(data, []byte(`"session/prompt"`)) != 1 || !bytes.Contains(data, []byte("earlier work")) || !bytes.Contains(data, []byte("original brief")) {
				t.Fatalf("recovered conversation: %s %v", data, err)
			}
		})
	}
}

func TestAgyOtherStartupErrorsStillFailOpen(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeagent.EnvVar, "1")
	account, sessions := t.TempDir(), t.TempDir()
	writeFakeAgyToken(t, account)
	hello := contract.BoxHelloResponse{Harness: contract.HarnessAgy, Agy: &contract.BoxAgy{Binary: exe, GeminiDir: account, Exit: contract.AgyExitPath}, Model: contract.ModelChoice{ID: "gemini-3.8-flash"}}
	open := func() (*agySession, error) {
		return openAgy(t.Context(), hello, "127.0.0.1:7782", t.TempDir(), sessions, t.TempDir(), nil, &activity{}, func(string) {})
	}
	h, err := open()
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	t.Setenv("FAKE_AGY_RESUME_RESTRICTION", "1")
	if h, err := open(); h != nil || err == nil || !strings.Contains(err.Error(), "session/resume failed") {
		t.Fatalf("unexpected resume result: %v, %v", h, err)
	}
}
