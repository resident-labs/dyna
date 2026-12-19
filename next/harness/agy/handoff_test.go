package agy

import (
	"bytes"
	"context"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/handoff"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// lastPrompt is the whole of the last prompt the agent received.
func lastPrompt(t *testing.T, r *rig) string {
	t.Helper()
	prompts := r.prompts(t)
	return strings.Join(prompts[len(prompts)-1], "\n")
}

func mirrorText(t *testing.T, h *Harness) string {
	t.Helper()
	data, err := os.ReadFile(h.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHandoffRidesTheFirstPromptOfAFreshSessionOnce(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	start(t, h, "t1", input(1, "say hello"))
	first := lastPrompt(t, r)
	if !strings.Contains(first, "<user_request>\nEARLIER CONTEXT\n\nUser message:\nsay hello\n</user_request>") {
		t.Fatalf("first prompt = %s", first)
	}
	start(t, h, "t2", input(2, "say again"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("the handoff was sent twice")
	}
	// The mirror holds the user's own words, with the entry that carried the handoff marked.
	mirror := mirrorText(t, h)
	if strings.Contains(mirror, "EARLIER CONTEXT") || strings.Count(mirror, `"type":"handoff"`) != 1 {
		t.Fatalf("mirror = %s", mirror)
	}
	meta, _ := readMeta(c.SessionDir)
	if meta.Handoff != "" {
		t.Fatalf("meta keeps %q", meta.Handoff)
	}
}

func TestHandoffWithNoUserTextContinues(t *testing.T) {
	h, r, _ := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	if _, err := h.Continue(context.Background(), "t1", func() {}); err != nil {
		t.Fatal(err)
	}
	if got := lastPrompt(t, r); !strings.Contains(got, "EARLIER CONTEXT\n\nUser message:\nContinue where you left off.") {
		t.Fatalf("prompt = %s", got)
	}
}

func TestHandoffIsIgnoredWhenTheStoredSessionResumes(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	c.New, c.Handoff = false, "EARLIER CONTEXT"
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say again"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("a resumed session was handed a history")
	}
}

func TestSlashCommandIsNotGivenTheHandoffAndTheNextPromptIs(t *testing.T) {
	h, r, _ := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	start(t, h, "t1", input(1, "/help"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("a slash command carries the handoff")
	}
	start(t, h, "t2", input(2, "say hello"))
	if !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\nsay hello") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
}

func TestHandoffWaitsInTheSessionFileUntilAgyAcceptsAPrompt(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	h.Close()
	// A restart with no handoff in its config (the engine's flag was spent) still delivers it, in the session it opened.
	c.New, c.Handoff = false, ""
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t1", input(1, "say hello"))
	if !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\nsay hello") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
	if n := len(r.calls(t, "session/new")); n != 1 {
		t.Fatalf("session/new calls = %d", n)
	}
}

func TestACrashAfterAcceptNeverResendsTheHandoff(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	// The same boot again: the engine asks for a new conversation with the same handoff.
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say again"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("the handoff was sent again")
	}
	if n := len(r.calls(t, "session/new")); n != 1 || h2.SessionFile() != filepath.Join(c.SessionDir, "agy-1.jsonl") {
		t.Fatalf("a new session was opened: %d, %s", n, h2.SessionFile())
	}
}

func TestSessionAgyCannotResumeStartsFreshFromTheRecovery(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say the first words"))
	h.Close()
	t.Setenv("FAKE_AGY_MISSING", "fake-session-1")
	c.New = false
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	select {
	case n := <-r.notices:
		if !strings.Contains(n, "could not be resumed") {
			t.Fatalf("notice = %q", n)
		}
	default:
		t.Fatal("no notice")
	}
	start(t, h2, "t2", input(2, "say more"))
	got := lastPrompt(t, r)
	if !strings.Contains(got, handoff.Recovery+"\n\nUser message:\nsay more") || strings.Contains(got, "say the first words") {
		t.Fatalf("prompt = %s", got)
	}
	// Once agy took it, a later prompt carries it no more.
	start(t, h2, "t3", input(3, "say again"))
	if strings.Contains(lastPrompt(t, r), handoff.Recovery) {
		t.Fatal("the recovery was carried twice")
	}
	if h2.SessionFile() != filepath.Join(c.SessionDir, "agy-2.jsonl") {
		t.Fatalf("file = %s", h2.SessionFile())
	}
}

func TestResumeWithoutTheCapabilityStartsFreshFromTheRecovery(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say the first words"))
	h.Close()
	t.Setenv("FAKE_AGY_NO_RESUME", "1")
	c.New = false
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say more"))
	if got := lastPrompt(t, r); !strings.Contains(got, handoff.Recovery) || strings.Contains(got, "say the first words") {
		t.Fatalf("prompt = %s", got)
	}
}

func TestSignInErrorOnResumeIsNotAHandoff(t *testing.T) {
	h, _, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	t.Setenv("FAKE_AGY_AUTH_FAIL", "1")
	c.New = false
	if _, err := Open(context.Background(), c); err == nil {
		t.Fatal("a sign-in failure opened a session")
	}
}

func TestANewGenerationStartsAFreshSessionWithTheNewHistory(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "FIRST HISTORY", "1" })
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	// The same generation replayed is that session: no second one.
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	h2.Close()
	if n := len(r.calls(t, "session/new")); n != 1 {
		t.Fatalf("the same generation opened session %d", n)
	}
	// A new one starts a fresh native session with its own history.
	c.Handoff, c.HandoffGen = "SECOND HISTORY", "2"
	h3, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	start(t, h3, "t2", input(2, "say again"))
	got := lastPrompt(t, r)
	if n := len(r.calls(t, "session/new")); n != 2 || !strings.Contains(got, "SECOND HISTORY\n\nUser message:\nsay again") {
		t.Fatalf("sessions %d, prompt = %s", n, got)
	}
	meta, _ := readMeta(c.SessionDir)
	if meta.Gen != "2" || meta.Handoff != "" {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestClearDropsAHandoffNotYetDeliveredAndTheSameGenerationDoesNotBringItBack(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "7" })
	if err := h.NewConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t1", input(1, "say hello"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("/clear left the handoff pending")
	}
	h.Close()
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say again"))
	if strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT") {
		t.Fatal("the same generation brought the handoff back")
	}
}

func TestAPathIsNotASlashCommand(t *testing.T) {
	h, r, _ := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	start(t, h, "t1", input(1, "/box/work/dyna is the repo"))
	if !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\n/box/work/dyna is the repo") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
	for text, want := range map[string]bool{"/help": true, "  /compact now": true, "/box/work": false, "hello /x": false, "/": false} {
		if slashCommand.MatchString(text) != want {
			t.Errorf("slash(%q) != %v", text, want)
		}
	}
}

func TestAPromptAgyRefusesAsInvalidKeepsTheHandoffPending(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "rejectprompt")}, nil); err == nil {
		t.Fatal("the refusal was not reported")
	}
	meta, _ := readMeta(c.SessionDir)
	if meta.Status != handoffPending || meta.Handoff == "" || handoffDelivered(h.SessionFile(), meta.Gen) {
		t.Fatalf("meta = %+v: the refused prompt consumed the handoff", meta)
	}
	start(t, h, "t2", input(2, "say hello"))
	if !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\nsay hello") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
}

func TestAHandoffWhoseDeliveryIsUncertainIsGivenToAFreshSession(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	res, _ := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "crash")}, nil)
	_ = res
	h.Close()
	meta, _ := readMeta(c.SessionDir)
	if meta.Handoff == "" || meta.Status != handoffSending {
		t.Fatalf("meta = %+v: an unanswered prompt is not marked as being sent", meta)
	}
	// The next run cannot know whether agy took it: a fresh native session gets it again (T3 ContextHandoffDeliveryUncertainError).
	c.New = false
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say hello"))
	if n := len(r.calls(t, "session/new")); n != 2 || !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\nsay hello") {
		t.Fatalf("sessions %d, prompt = %s", n, lastPrompt(t, r))
	}
}

func TestAResumeRefusedForAnAccountFailureFailsOnce(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	t.Setenv("FAKE_AGY_RESUME_RESTRICTION", "1")
	c.New = false
	if next, err := Open(context.Background(), c); err == nil || len(r.calls(t, "session/new")) != 1 {
		if next != nil {
			next.Close()
		}
		t.Fatalf("open = %v, session/new calls = %d", err, len(r.calls(t, "session/new")))
	}
}

func TestASteerCannotConsumeTheHandoffAnotherPromptCarries(t *testing.T) {
	dir := t.TempDir()
	read, write := io.Pipe()
	defer read.Close()
	defer write.Close()
	var sent bytes.Buffer
	p := &process{client: &acp.Process{Client: acp.NewClient(read, &sent, acp.Handler{})}}
	tn := &turn{id: "t", open: 2, wake: make(chan struct{}, 1), queued: make(chan struct{})}
	var warnings atomic.Int32
	paused, release := make(chan struct{}), make(chan struct{})
	h := &Harness{p: p, turn: tn, sessionID: "native", mirror: filepath.Join(dir, "agy-1.jsonl"), handoff: "PENDING_HISTORY", hstatus: handoffPending, cfg: Config{GeminiDir: dir, SessionDir: dir, Notice: func(string) {
		if warnings.Add(1) == 1 {
			close(paused)
			<-release
		}
	}}}
	result := make(chan error, 1)
	go func() { result <- h.begin(tn, []contract.TurnInput{input(1, "normal follow up")}, nil, false) }()
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the follow-up did not reach the pause")
	}
	// The carrying prompt is built and not yet sent; a steer and a second prompt meanwhile carry nothing and settle nothing.
	err := h.begin(tn, []contract.TurnInput{input(2, "interruption")}, nil, true)
	err2 := h.begin(tn, []contract.TurnInput{input(3, "another")}, nil, false)
	before := sent.String()
	h.mu.Lock()
	still := h.handoff
	h.mu.Unlock()
	close(release)
	if err != nil || err2 != nil || <-result != nil {
		t.Fatal(err, err2)
	}
	if strings.Contains(before, "PENDING_HISTORY") || still != "PENDING_HISTORY" {
		t.Fatalf("the history was sent early or consumed: %q, %q", before, still)
	}
	if n := strings.Count(sent.String(), "PENDING_HISTORY"); n != 1 {
		t.Fatalf("the history was sent %d times", n)
	}
}

func TestAnExplicitNewGenerationWinsOverAnUncertainOldOne(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "OLD HISTORY", "1" })
	h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "crash")}, nil)
	h.Close()
	c.Handoff, c.HandoffGen = "NEW HISTORY", "2"
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t2", input(2, "say hello"))
	got := lastPrompt(t, r)
	if !strings.Contains(got, "NEW HISTORY\n\nUser message:\nsay hello") || strings.Contains(got, "OLD HISTORY") {
		t.Fatalf("prompt = %s", got)
	}
}

func TestAClearedGenerationIsNeverSuppliedAgain(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "CLEARED HISTORY", "7" })
	if err := h.NewConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.Close()
	// The same generation replayed, and agy cannot resume the session: nothing brings the cleared history back.
	t.Setenv("FAKE_AGY_MISSING", "fake-session-1")
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t1", input(1, "say hello"))
	if strings.Contains(lastPrompt(t, r), "CLEARED HISTORY") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
}

func TestAnExplicitGenerationWithNoHistoryStillStandsForItsSession(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "", "9" })
	start(t, h, "t1", input(1, "say hello"))
	h.Close()
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if n := len(r.calls(t, "session/new")); n != 1 {
		t.Fatalf("the same empty generation opened session %d", n)
	}
}

func TestAHandoffMarkThatCannotBeSavedStopsTheSend(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "EARLIER CONTEXT", "1" })
	// The session file is written through a temporary file; a directory in its place makes every save fail.
	if err := os.Mkdir(filepath.Join(c.SessionDir, "agy-session.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Start(context.Background(), "t1", []contract.TurnInput{input(1, "say hello")}, nil); err == nil {
		t.Fatal("the prompt was sent without its handoff mark being saved")
	}
	if n := len(r.calls(t, "session/prompt")); n != 0 {
		t.Fatalf("%d prompts reached agy", n)
	}
	// The handoff is pending again, for the next prompt.
	os.Remove(filepath.Join(c.SessionDir, "agy-session.json.tmp"))
	start(t, h, "t2", input(2, "say hello"))
	if !strings.Contains(lastPrompt(t, r), "EARLIER CONTEXT\n\nUser message:\nsay hello") {
		t.Fatalf("prompt = %s", lastPrompt(t, r))
	}
}

// A replacement session after a /clear and the work that followed it starts from the recovery notice and carries no earlier text, from
// before the clear or after it. The earlier files stay.
func TestAReplacementAfterAClearCarriesNoEarlierText(t *testing.T) {
	// A generation the clear leaves cleared, as a box's is.
	h, r, c := open(t, nil, func(c *Config) { c.HandoffGen = "7" })
	start(t, h, "t1", input(1, "say before the clear"))
	if err := h.NewConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t2", input(2, "say after the clear"))
	h.Close()
	t.Setenv("FAKE_AGY_MISSING", "fake-session-2")
	c.New = false
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	start(t, h2, "t3", input(3, "say more"))
	got := lastPrompt(t, r)
	if !strings.Contains(got, handoff.Recovery) || strings.Contains(got, "say after the clear") || strings.Contains(got, "say before the clear") {
		t.Fatalf("prompt = %s", got)
	}
	start(t, h2, "t4", input(4, "say again"))
	if strings.Contains(lastPrompt(t, r), handoff.Recovery) {
		t.Fatal("the recovery was carried twice")
	}
	// The earlier files are still there for the transcript.
	if _, err := os.Stat(filepath.Join(c.SessionDir, "agy-1.jsonl")); err != nil {
		t.Fatal(err)
	}
}

// A replacement for a session agy cannot resume stays in the engine's generation and starts from the recovery notice once; a restart
// before its first prompt opens no third session and carries neither the original history nor the earlier words.
func TestAReplacementStaysInTheGenerationAndCarriesTheRecoveryOnce(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "ORIGINAL HISTORY", "7" })
	start(t, h, "t1", input(1, "say the first words"))
	h.Close()
	t.Setenv("FAKE_AGY_MISSING", "fake-session-1")
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	h2.Close()
	meta, _ := readMeta(c.SessionDir)
	if meta.Gen != "7" || meta.Status != handoffPending || meta.Handoff != handoff.Recovery {
		t.Fatalf("meta = %+v", meta)
	}
	t.Setenv("FAKE_AGY_MISSING", "") // the fake names its sessions from 1 in every process, so the replacement has the refused id
	h3, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	start(t, h3, "t2", input(2, "say more"))
	got := lastPrompt(t, r)
	if n := len(r.calls(t, "session/new")); n != 2 || strings.Contains(got, "ORIGINAL HISTORY") || strings.Contains(got, "say the first words") || !strings.Contains(got, handoff.Recovery) {
		t.Fatalf("sessions %d, prompt = %s", n, got)
	}
	start(t, h3, "t3", input(3, "say again"))
	if strings.Contains(lastPrompt(t, r), handoff.Recovery) {
		t.Fatal("the recovery was carried twice")
	}
	meta, _ = readMeta(c.SessionDir)
	if meta.Gen != "7" || meta.Status != handoffAccepted || meta.Handoff != "" {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestAClearedGenerationStaysClearedAcrossAReplacementAndARestart(t *testing.T) {
	h, r, c := open(t, nil, func(c *Config) { c.Handoff, c.HandoffGen = "CLEARED HISTORY", "7" })
	if err := h.NewConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.Close()
	t.Setenv("FAKE_AGY_MISSING", "fake-session-1")
	h2, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	h2.Close()
	t.Setenv("FAKE_AGY_MISSING", "")
	h3, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	start(t, h3, "t1", input(1, "say hello"))
	// The replacement starts from the recovery notice, whose transcript begins at the clear, and never from the cleared history.
	if got := lastPrompt(t, r); strings.Contains(got, "CLEARED HISTORY") || !strings.Contains(got, handoff.Recovery) {
		t.Fatalf("prompt = %s", got)
	}
	if meta, _ := readMeta(c.SessionDir); meta.Gen != "7" {
		t.Fatalf("meta = %+v", meta)
	}
}

// A bind whose session agy refuses to open leaves the session it would have replaced, in memory and on disk; the same generation again
// opens a new session and carries the binding's recovery.
func TestABindAgyRefusesLeavesTheGenerationUntaken(t *testing.T) {
	t.Setenv("FAKE_AGY_NEW_FAIL", "2")
	h, r, c := open(t, nil, nil)
	writeCheckpoint(t, c, h.sessionID, 7114)
	start(t, h, "t1", input(1, "say before"))
	before, _ := readMeta(c.SessionDir)
	binding := contract.ConversationStart{Generation: "g2", Recovery: "G2_RECOVERY"}
	if err := h.Bind(t.Context(), binding); err == nil {
		t.Fatal("the refused session was bound")
	}
	if after, _ := readMeta(c.SessionDir); h.Generation() != "" || after.Gen != before.Gen || after.SessionID != before.SessionID || after.Mirror != before.Mirror || after.LastCheckpoint != 7114 {
		t.Fatalf("generation %q, saved %+v, before %+v", h.Generation(), after, before)
	}
	if err := h.Bind(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	if after, err := readMeta(c.SessionDir); err != nil || after.LastCheckpoint != 0 {
		t.Fatalf("replacement inherited previous checkpoint: %+v %v", after, err)
	}
	start(t, h, "t2", input(2, "say after"))
	if got := lastPrompt(t, r); !strings.Contains(got, "G2_RECOVERY") || h.Generation() != "g2" || len(r.calls(t, "session/new")) != 3 {
		t.Fatalf("generation %q, session/new calls %d, prompt = %s", h.Generation(), len(r.calls(t, "session/new")), got)
	}
}

// A bind whose new session cannot be saved leaves the earlier generation with its own session, never paired with the new one.
func TestABindWhoseStateCannotBeSavedKeepsTheEarlierSession(t *testing.T) {
	h, r, c := open(t, nil, nil)
	start(t, h, "t1", input(1, "say before"))
	h.mu.Lock()
	id := h.sessionID
	h.mu.Unlock()
	mirror := h.SessionFile()
	blocker := filepath.Join(c.SessionDir, "agy-session.json.tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	binding := contract.ConversationStart{Generation: "g2", Recovery: "G2_RECOVERY"}
	if err := h.Bind(t.Context(), binding); err == nil {
		t.Fatal("a session whose state was not saved was bound")
	}
	h.mu.Lock()
	gen, after := h.gen, h.sessionID
	h.mu.Unlock()
	if gen != "" || after != id || h.SessionFile() != mirror {
		t.Fatalf("generation %q, session %q (was %q), mirror %s (was %s)", gen, after, id, h.SessionFile(), mirror)
	}
	os.Remove(blocker)
	if err := h.Bind(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t2", input(2, "say after"))
	if got := lastPrompt(t, r); !strings.Contains(got, "G2_RECOVERY") || h.SessionFile() == mirror {
		t.Fatalf("mirror %s, prompt = %s", h.SessionFile(), got)
	}
}
