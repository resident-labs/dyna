package helps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeSessionDateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude-session-dates.state")
	pin := func(session, date string) string {
		key, _, _, _, _ := BeginClaudeContinuity("credential", session, false, "")
		return PinClaudeSessionDate(key, session, date, 24*time.Hour)
	}
	restart := func(stop func()) func() {
		stop()
		ResetClaudeDiagnosticsForTest()
		return KeepClaudeSessionDates(path)
	}
	t.Cleanup(ResetClaudeDiagnosticsForTest)
	ResetClaudeDiagnosticsForTest()

	stop := KeepClaudeSessionDates(path)
	pin("old", "2026-12-23")
	stop = restart(stop)
	if got := pin("old", "2026-12-24"); got != "2026-12-23" {
		t.Fatalf("after a restart on the next day the date is %s", got)
	}
	if got := pin("new", "2026-12-24"); got != "2026-12-24" {
		t.Fatalf("a new session got the date %s", got)
	}

	// A process that is killed has saved the dates too.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, _ := os.ReadFile(path); strings.Contains(string(data), ClaudeSessionDatePinKey("new")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the new date was not saved while running")
		}
		time.Sleep(20 * time.Millisecond)
	}

	past := -time.Second
	ExpireClaudeDiagnosticsForTest(false, &past)
	stop = restart(stop)
	if got := pin("old", "2026-12-25"); got != "2026-12-25" {
		t.Fatalf("an expired date came back as %s", got)
	}

	stop()
	if err := os.WriteFile(path, []byte(`{"broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	ResetClaudeDiagnosticsForTest()
	stop = KeepClaudeSessionDates(path)
	defer stop()
	if got := pin("old", "2026-12-26"); got != "2026-12-26" {
		t.Fatalf("a broken file gave the date %s", got)
	}
}
