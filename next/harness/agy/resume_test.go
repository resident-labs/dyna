package agy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
)

// An idle worker begins with private state owned by one generation. The
// exact mirror, not the latest file in the directory, is what it reopens.
func savedRuntime(t *testing.T) (Config, SessionMeta, *rig) {
	t.Helper()
	h, r, c := open(t, nil, func(c *Config) { c.LegacyBox = false })
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "generation-1"}); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t1", input(1, "say before"))
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	c.New, c.Resume, c.HandoffGen = false, h.SessionFile(), "generation-1"
	meta, err := readMeta(c.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	return c, meta, r
}

func TestRuntimeResumesOnlyAnExactConversation(t *testing.T) {
	c, _, r := savedRuntime(t)
	if err := os.WriteFile(filepath.Join(c.SessionDir, "agy-9.jsonl"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.SessionFile() != c.Resume || len(r.calls(t, "session/resume")) != 1 || len(r.calls(t, "session/new")) != 1 {
		t.Fatal(h.SessionFile(), r.messages(t))
	}
	if delivered, err := h.Delivered(t.Context(), 1); err != nil || !delivered {
		t.Fatal(delivered, err)
	}
	start(t, h, "t2", input(2, "say after"))
	if got := lastPrompt(t, r); strings.Contains(got, "before") {
		t.Fatal(got)
	}
}

func TestRuntimeInvalidBindingFailsBeforeLaunch(t *testing.T) {
	for _, reason := range []string{"no metadata", "no session", "no mirror", "wrong mirror", "wrong generation", "missing generation", "no explicit resume", "foreign path", "new and resume", "caller history", "cleared mirror", "ambiguous delivery", "partial marker", "old marker"} {
		t.Run(reason, func(t *testing.T) {
			c, meta, r := savedRuntime(t)
			marker := `{"type":"handoff","kind":"engine","gen":"generation-1"}`
			var err error
			switch reason {
			case "no metadata":
				err = os.Remove(filepath.Join(c.SessionDir, "agy-session.json"))
			case "no session":
				meta.SessionID = ""
			case "no mirror":
				err = os.Remove(c.Resume)
			case "wrong mirror":
				meta.Mirror = "agy-2.jsonl"
			case "wrong generation":
				c.HandoffGen = "generation-2"
			case "missing generation":
				c.HandoffGen = ""
			case "no explicit resume":
				c.Resume = ""
			case "foreign path":
				c.Resume = filepath.Join(t.TempDir(), meta.Mirror)
			case "new and resume":
				c.New = true
			case "caller history":
				c.Handoff = "stale"
			case "cleared mirror":
				meta.Cleared = []string{meta.Mirror}
			case "ambiguous delivery", "partial marker", "old marker":
				meta.Handoff, meta.Status = "pending context", handoffSending
				if reason == "partial marker" {
					err = os.WriteFile(c.Resume, []byte(marker), 0600)
				}
				if reason == "old marker" {
					err = os.WriteFile(c.Resume, []byte(marker+"\n"+strings.Repeat("x", 64<<10)+"\n"), 0600)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if reason != "no metadata" {
				if err := writeMeta(c.SessionDir, meta); err != nil {
					t.Fatal(err)
				}
			}
			if h, err := Open(t.Context(), c); err == nil {
				h.Close()
				t.Fatal("resumed")
			} else {
				validRequest := !c.New && c.Handoff == "" && c.Resume != "" && c.HandoffGen != ""
				if (err == ErrStateLost) != validRequest {
					t.Fatalf("wrong resume error: %v", err)
				}
			}
			if len(r.calls(t, "initialize")) != 1 {
				t.Fatal("invalid binding launched provider")
			}
		})
	}
}

func TestExactResumeHandoffDelivery(t *testing.T) {
	for _, status := range []string{handoffSending, handoffPending} {
		t.Run(status, func(t *testing.T) {
			c, meta, r := savedRuntime(t)
			meta.Status, meta.Handoff = status, "recovery"
			if err := writeMeta(c.SessionDir, meta); err != nil {
				t.Fatal(err)
			}
			if status == handoffSending {
				data := strings.Repeat("x", 128<<10) + "\n" + `{"type":"handoff","kind":"engine","gen":"generation-1"}` + "\n"
				if err := os.WriteFile(c.Resume, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			mirror, err := os.Open(c.Resume)
			if err != nil {
				t.Fatal(err)
			}
			defer mirror.Close()
			if !meta.CanResume(c.HandoffGen, filepath.Base(c.Resume), mirror) {
				t.Fatal("refresh would reject a resumable handoff")
			}
			h, err := Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			start(t, h, "t2", input(2, "say after"))
			if got := lastPrompt(t, r); strings.Contains(got, "recovery") != (status == handoffPending) {
				t.Fatal(got)
			}
			start(t, h, "t3", input(3, "say again"))
			if got := lastPrompt(t, r); strings.Contains(got, "recovery") {
				t.Fatal(got)
			}
		})
	}
}

func TestRuntimeRefusedResumeDoesNotCreateAnotherConversation(t *testing.T) {
	for _, key := range []string{"FAKE_AGY_NO_RESUME", "FAKE_AGY_MISSING"} {
		t.Run(key, func(t *testing.T) {
			c, meta, r := savedRuntime(t)
			t.Setenv(key, meta.SessionID)
			if _, err := Open(t.Context(), c); err != ErrStateLost {
				t.Fatal(err)
			}
			if len(r.calls(t, "session/new")) != 1 || len(r.calls(t, "session/prompt")) != 1 {
				t.Fatal("local fallback")
			}
		})
	}
}

func TestBrokenRuntimeWaitsForEngineRecovery(t *testing.T) {
	h, r, _ := open(t, nil, func(c *Config) { c.LegacyBox = false })
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "generation-1"}); err != nil {
		t.Fatal(err)
	}
	start(t, h, "bad", input(1, "signature"))
	if _, err := h.Start(t.Context(), "retry", []contract.TurnInput{input(2, "go")}, func() {}); !errors.Is(err, errResumeRejected) {
		t.Fatal(err)
	}
	if len(r.calls(t, "initialize")) != 1 || len(r.calls(t, "session/new")) != 1 || len(r.prompts(t)) != 1 {
		t.Fatal("locally replaced a broken native session")
	}
}

func TestCanParkRequiresSettledRuntime(t *testing.T) {
	c, _, _ := savedRuntime(t)
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if !h.CanPark() {
		t.Fatal("idle resume refused")
	}
	h.starting.Lock()
	busy := h.CanPark()
	h.starting.Unlock()
	if busy {
		t.Fatal("park during setup")
	}
	running := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := h.Start(t.Context(), "t2", []contract.TurnInput{input(2, "hold")}, func() { close(running) })
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatal("turn ended early", err)
	case <-running:
	}
	if err := h.FollowUp(t.Context(), input(3, "say after")); err != nil {
		t.Fatal(err)
	}
	if h.CanPark() {
		t.Fatal("park during turn")
	}
	if err := h.Steer(t.Context(), input(4, "change course")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !h.CanPark() {
		t.Fatal("settled turn", err)
	}
	h.mu.Lock()
	h.hstatus = handoffSending
	h.mu.Unlock()
	if h.CanPark() {
		t.Fatal("park with uncertain handoff")
	}
	h.mu.Lock()
	h.hstatus, h.detached = handoffAccepted, true
	h.mu.Unlock()
	if h.CanPark() {
		t.Fatal("park with detached work")
	}
}

func TestRuntimeResumeFailureIsNotStateLoss(t *testing.T) {
	for key, want := range map[string]error{
		"FAKE_AGY_RESUME_RESTRICTION": ErrResumeFailed,
		"FAKE_AGY_RESUME_UNKNOWN":     ErrResumeFailed,
		"FAKE_AGY_AUTH_FAIL":          ErrSignInRequired,
		"FAKE_AGY_AUTH_SUBSCRIPTION":  ErrSubscriptionRequired,
		"FAKE_AGY_VERSION":            ErrResumeLaunch,
	} {
		t.Run(key, func(t *testing.T) {
			c, _, r := savedRuntime(t)
			t.Setenv(key, "1")
			if _, err := Open(t.Context(), c); err != want {
				t.Fatalf("got %v, want %v", err, want)
			}
			if len(r.calls(t, "session/new")) != 1 || len(r.prompts(t)) != 1 {
				t.Fatal("failed resume created a new session or sent a prompt")
			}
		})
	}
}

func TestResumeRequiresConfirmedShutdownEvenAfterARefusal(t *testing.T) {
	c, _, r := savedRuntime(t)
	h, err := Prepare(c)
	if err != nil {
		t.Fatal(err)
	}
	// A definitive resume rejection is only state loss if the CLI joined.
	failure := errors.Join(errResumeRejected, acp.ErrStopUnconfirmed)
	if err := h.setupFailure(failure, ErrResumeFailed); err != acp.ErrStopUnconfirmed || h.CanPark() || h.StateLost() {
		t.Fatalf("unsafe classification of failed shutdown: %v", err)
	}
	if err := h.Connect(t.Context()); err != acp.ErrStopUnconfirmed || len(r.calls(t, "initialize")) != 1 {
		t.Fatalf("reopened over unconfirmed shutdown: %v", err)
	}
	if err := h.Close(); err != acp.ErrStopUnconfirmed {
		t.Fatalf("confirmed retirement: %v", err)
	}
}

func TestRuntimeOpensOnlyOneSessionForFirstBinding(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.LegacyBox = false })
	if _, err := h.Start(t.Context(), "early", []contract.TurnInput{input(1, "no")}, func() {}); err == nil || len(r.prompts(t)) != 0 {
		t.Fatal("unbound runtime accepted a turn")
	}
	// Failure to write the binding must not leave the harness bound.
	block := filepath.Join(c.SessionDir, "agy-session.json.tmp")
	if err := os.Mkdir(block, 0700); err != nil {
		t.Fatal(err)
	}
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "gen", Recovery: "recover"}); err == nil || h.Generation() != "" {
		t.Fatal("uncommitted binding", err)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "gen", Recovery: "recover"}); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t1", input(1, "say hi"))
	if got := lastPrompt(t, r); len(r.calls(t, "session/new")) != 1 || !strings.Contains(got, "recover") {
		t.Fatal(got, r.messages(t))
	}
}

// An answered cancellation leaves a usable session. A CLI that had to be
// killed with a prompt still outstanding has no safe native continuation.
func TestRuntimeInterruptedPromptIsNeverResumed(t *testing.T) {
	for _, prompt := range []string{"hold", "stubborn"} {
		t.Run(prompt, func(t *testing.T) {
			h, r, _ := open(t, nil, func(c *Config) { c.LegacyBox = false })
			if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "one"}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if _, err := h.Start(ctx, "one", []contract.TurnInput{input(1, prompt)}, cancel); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			killed := prompt == "stubborn"
			if h.StateLost() != killed || h.CanPark() == killed {
				t.Fatalf("lost=%v, park=%v", h.StateLost(), h.CanPark())
			}
			if killed {
				if err := h.Connect(t.Context()); err != ErrStateLost {
					t.Fatalf("reconnect: %v", err)
				}
			} else if res := start(t, h, "two", input(2, "say again")); res.Final != "again" {
				t.Fatalf("reply: %+v", res)
			}
			if err := h.Close(); err != nil || h.StateLost() != killed {
				t.Fatalf("close: %v, lost=%v", err, h.StateLost())
			}
			if len(r.calls(t, "initialize")) != 1 || len(r.calls(t, "session/new")) != 1 || len(r.calls(t, "session/resume")) != 0 {
				t.Fatal("reopened the conversation")
			}
		})
	}
}

func TestPromptBaselineSurvivesWarmAndColdRestarts(t *testing.T) {
	c, _, r := savedRuntime(t)
	c.Instructions = "cold update"
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "t2", input(2, "say cold"))
	if got := lastPrompt(t, r); !strings.Contains(got, "Changed section preamble:\n@@") || !strings.Contains(got, "-be Dyna\n+cold update\n") || strings.Contains(got, "<dyna_instructions>") {
		t.Fatalf("cold restart: %s", got)
	}
	// The same process survives another engine restart. A native command
	// must not consume the update before the next ordinary question.
	sections := []contract.ContextSection{{Key: contract.ContextPreamble, Text: "warm update"}, {Key: contract.ContextTodos, Text: "ship"}}
	h.SetPromptSections(t.Context(), sections)
	start(t, h, "t3", input(3, "/help"))
	if got := lastPrompt(t, r); got != "/help" {
		t.Fatal(got)
	}
	start(t, h, "t4", input(4, "say warm"))
	if got := lastPrompt(t, r); !strings.Contains(got, "-cold update\n+warm update\n") || strings.Count(got, "[Context update]") != 1 || strings.Contains(got, "<external_preamble>") {
		t.Fatalf("warm restart: %s", got)
	}
	mirror := mirrorText(t, h)
	if strings.Count(mirror, `"custom_message"`) != 2 || strings.Count(mirror, `"role":"user"`) != 4 {
		t.Fatal(mirror)
	}
	for _, line := range strings.Split(mirror, "\n") {
		if strings.Contains(line, `"role":"user"`) && strings.Contains(line, "update") {
			t.Fatal(line)
		}
		if !strings.Contains(line, `"custom_message"`) {
			continue
		}
		_, changes, ok := pig.ParseContextUpdate([]byte(line))
		if !ok || !strings.Contains(line, `"display":false`) || changes[0].Name != "preamble" || changes[0].Change != contract.PromptSectionChanged {
			t.Fatal(line)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h, err = Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.SetPromptSections(t.Context(), sections)
	start(t, h, "t5", input(5, "say again"))
	if got := lastPrompt(t, r); got != "say again" {
		t.Fatalf("repeated unchanged instructions: %s", got)
	}
}

func TestUnacceptedPromptDoesNotAdvanceRestartBaseline(t *testing.T) {
	for _, prompt := range []string{"refusal", "quota", "hold"} {
		t.Run(prompt, func(t *testing.T) {
			c, _, r := savedRuntime(t)
			c.Instructions = "changed"
			h, err := Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if prompt == "hold" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if _, err := h.Start(ctx, "t2", []contract.TurnInput{input(2, prompt)}, cancel); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			} else if got := start(t, h, "t2", input(2, prompt)); got.Outcome != contract.TurnFailed {
				t.Fatal(got)
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			h, err = Open(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			start(t, h, "t3", input(3, "say retry"))
			if got := lastPrompt(t, r); !strings.Contains(got, "-be Dyna\n+changed\n") {
				t.Fatal(got)
			}
		})
	}
}

func TestMissingOrCompactedBaselineStartsInFullOnce(t *testing.T) {
	c, meta, r := savedRuntime(t)
	meta.Sections, meta.Runtime = nil, "" // pre-upgrade state has no prompt receipt
	if err := writeMeta(c.SessionDir, meta); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"upgrade", "compaction"} {
		h, err := Open(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		start(t, h, reason, input(2, "say first"))
		if got := lastPrompt(t, r); strings.Count(got, "<dyna_instructions>\nbe Dyna") != 1 || strings.Contains(got, "[Context update]") {
			t.Fatalf("%s: %s", reason, got)
		}
		start(t, h, reason+"-next", input(3, "say again"))
		if got := lastPrompt(t, r); got != "say again" {
			t.Fatal(got)
		}
		if reason == "upgrade" {
			if result, err := h.Compact(t.Context(), 1); err != nil || !result.Compacted {
				t.Fatal(result, err)
			}
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResumeWithoutCheckpointReceiptRestoresOnce(t *testing.T) {
	c, meta, r := savedRuntime(t)
	writeCheckpoint(t, c, meta.SessionID, 504)
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "first", input(2, "say first"))
	if got := lastPrompt(t, r); !strings.Contains(got, "<dyna_instructions>\nbe Dyna") {
		t.Fatal(got)
	}
	start(t, h, "second", input(3, "say again"))
	if got := lastPrompt(t, r); got != "say again" {
		t.Fatal(got)
	}
}

func TestSilentCheckpointWithoutPromptBaseline(t *testing.T) {
	for _, scenario := range []string{"stopped first turn", "legacy metadata"} {
		t.Run(scenario, func(t *testing.T) {
			var calls int
			restore := func(context.Context) ([]contract.ContextSection, error) {
				calls++
				return []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "verified skill"}}, nil
			}
			var h *Harness
			var r *rig
			var c Config
			if scenario == "stopped first turn" {
				h, r, c = open(t, nil, func(c *Config) {
					c.LegacyBox = false
					c.RestoreSkills = restore
				})
				if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "g"}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := h.Start(ctx, "first", []contract.TurnInput{input(1, "hold")}, func() {
					writeCheckpoint(t, c, h.sessionID, 504)
					cancel()
				})
				if !errors.Is(err, context.Canceled) || h.StateLost() {
					t.Fatal(err, h.StateLost())
				}
			} else {
				var meta SessionMeta
				c, meta, r = savedRuntime(t)
				meta.Sections = nil // Older metadata had no promptSections.
				if err := writeMeta(c.SessionDir, meta); err != nil {
					t.Fatal(err)
				}
				writeCheckpoint(t, c, meta.SessionID, 504)
				c.RestoreSkills = restore
				var err error
				h, err = Open(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
			}
			start(t, h, "restore", input(2, "say retry"))
			if got := lastPrompt(t, r); calls != 1 || !strings.Contains(got, "<dyna_instructions>") || !strings.Contains(got, "<loaded_skills>\nverified skill") {
				t.Fatalf("restore calls=%d, prompt=%s", calls, got)
			}
			if meta, err := readMeta(c.SessionDir); err != nil || meta.LastCheckpoint != 504 || meta.Restore {
				t.Fatal(meta, err)
			}
			start(t, h, "unchanged", input(3, "say again"))
			if got := lastPrompt(t, r); calls != 1 || got != "say again" {
				t.Fatal(calls, got)
			}
		})
	}
}

func TestSkillsAfterCompaction(t *testing.T) {
	c, _, r := savedRuntime(t)
	ctx := t.Context()
	var calls int
	skills := []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "fresh skill"}}
	c.RestoreSkills = func(ctx context.Context) ([]contract.ContextSection, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded skill lookup")
		}
		calls++
		if calls == 1 {
			return nil, errors.New("engine unavailable")
		}
		return skills, nil
	}
	h, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	start(t, h, "warm", input(2, "say warm"))
	if result, err := h.Compact(ctx, 1); err != nil || !result.Compacted {
		t.Fatal(result, err)
	}
	writeCheckpoint(t, c, h.sessionID, 504)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h, err = Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "stale skill"}})
	start(t, h, "slash", input(3, "/help"))
	if calls != 0 || lastPrompt(t, r) != "/help" {
		t.Fatal(calls, lastPrompt(t, r))
	}
	if _, err = h.Start(ctx, "unavailable", []contract.TurnInput{input(4, "say retry")}, nil); err == nil || lastPrompt(t, r) != "/help" {
		t.Fatal("dispatched stale skill on lookup failure", err)
	}
	start(t, h, "retry", input(4, "say retry"))
	if got := lastPrompt(t, r); calls != 2 || strings.Count(got, "<loaded_skills>\nfresh skill") != 1 || strings.Contains(got, "stale skill") {
		t.Fatal(calls, got)
	}
	h.SetPromptSections(ctx, skills)
	start(t, h, "unchanged", input(5, "say again"))
	if got := lastPrompt(t, r); got != "say again" {
		t.Fatal(got)
	}
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "edited skill"}})
	start(t, h, "edited", input(6, "say edited"))
	if got := lastPrompt(t, r); !strings.Contains(got, "Changed section loaded_skills:") || !strings.Contains(got, "-fresh skill\n+edited skill") {
		t.Fatal(got)
	}
	h.SetPromptSections(ctx, nil)
	start(t, h, "removed", input(7, "say removed"))
	if got := lastPrompt(t, r); calls != 2 || !strings.Contains(got, "Removed section loaded_skills.") {
		t.Fatal(calls, got)
	}
}

func TestAutomaticCompactionPromotesOnce(t *testing.T) {
	c, _, r := savedRuntime(t)
	var calls int
	c.RestoreSkills = func(context.Context) ([]contract.ContextSection, error) { calls++; return nil, nil }
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	send := func(status string) {
		h.notify("session/update", []byte(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"compaction_update","compactionId":"event-1","status":%q}}`, h.sessionID, status)))
	}
	send("in_progress")
	send("failed")
	start(t, h, "warm", input(2, "say warm"))
	if calls != 0 {
		t.Fatal(calls)
	}
	send("completed")
	writeCheckpoint(t, c, h.sessionID, 7114)
	h.SetPromptSections(t.Context(), []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "revoked"}})
	start(t, h, "restore", input(3, "say restore"))
	if got := lastPrompt(t, r); calls != 1 || strings.Contains(got, "revoked") {
		t.Fatal(calls, got)
	}
	send("completed")
	start(t, h, "duplicate", input(4, "say warm"))
	if got := lastPrompt(t, r); calls != 1 || got != "say warm" {
		t.Fatal(calls, got)
	}
}
