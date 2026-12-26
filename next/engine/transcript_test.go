package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func transcriptCaller(t *testing.T) (*Service, context.Context, contract.Principal) {
	t.Helper()
	s, _, session, ctx := setup(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	return s, ctx, contract.Principal{Kind: contract.PrincipalSession, Session: session}
}

func transcripts(t *testing.T, s *Service, ctx context.Context, caller contract.Principal) string {
	t.Helper()
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		t.Fatal(err)
	}
	return s.layout.Transcripts(session.Room, caller.Session)
}

func appendTranscript(s *Service, ctx context.Context, caller contract.Principal, path string, offset int64, data string) (contract.TranscriptAppendResponse, *contract.Error) {
	return s.TranscriptAppend(ctx, caller, contract.TranscriptAppendRequest{Path: path, Offset: offset, Bytes: []byte(data)})
}

func TestTranscriptAppendResumesFromAckedOffset(t *testing.T) {
	s, ctx, caller := transcriptCaller(t)
	if resp, e := appendTranscript(s, ctx, caller, "sessions/a.jsonl", 0, "abc"); e != nil || resp.AckedOffset != 3 {
		t.Fatalf("first chunk = %+v, %v; want ack 3", resp, e)
	}
	// The box resends a chunk that spans the ack. Only the new tail is stored.
	if resp, e := appendTranscript(s, ctx, caller, "sessions/a.jsonl", 0, "abcdef"); e != nil || resp.AckedOffset != 6 {
		t.Fatalf("spanning chunk = %+v, %v; want ack 6", resp, e)
	}
	stored, err := os.ReadFile(filepath.Join(transcripts(t, s, ctx, caller), "sessions/a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != "abcdef" {
		t.Fatalf("stored = %q, want %q", stored, "abcdef")
	}
}

func TestTranscriptAppendRefusesGap(t *testing.T) {
	s, ctx, caller := transcriptCaller(t)
	if _, e := appendTranscript(s, ctx, caller, "a.jsonl", 0, "abc"); e != nil {
		t.Fatal(e)
	}
	if _, e := appendTranscript(s, ctx, caller, "a.jsonl", 9, "xyz"); e == nil || e.Code != contract.ErrConflict {
		t.Fatalf("gap error = %v; want conflict", e)
	}
}

// A session open across the move to room folders has an acknowledged offset and no copy. Writing at the offset would leave
// a hole of zero bytes, which then reads as the session's history, so the box goes back to the start of its own file.
func TestTranscriptAppendRewindsABoxWhoseCopyIsGone(t *testing.T) {
	for name, lose := range map[string]func(string) error{
		"missing": os.Remove,
		"short":   func(path string) error { return os.Truncate(path, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx, caller := transcriptCaller(t)
			if resp, e := appendTranscript(s, ctx, caller, "a.jsonl", 0, "abc"); e != nil || resp.AckedOffset != 3 {
				t.Fatalf("first chunk = %+v, %v", resp, e)
			}
			path := filepath.Join(transcripts(t, s, ctx, caller), "a.jsonl")
			if err := lose(path); err != nil {
				t.Fatal(err)
			}
			if resp, e := appendTranscript(s, ctx, caller, "a.jsonl", 3, "def"); e != nil || resp.AckedOffset != 0 {
				t.Fatalf("append past the lost copy = %+v, %v; want a rewind", resp, e)
			}
			if resp, e := appendTranscript(s, ctx, caller, "a.jsonl", 0, "abcdef"); e != nil || resp.AckedOffset != 6 {
				t.Fatalf("resend = %+v, %v", resp, e)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "abcdef" {
				t.Fatalf("copy = %q, %v", got, err)
			}
			fetched, e := s.TranscriptFetch(ctx, caller, contract.TranscriptFetchRequest{Path: "a.jsonl"})
			if e != nil || string(fetched.Bytes) != "abcdef" {
				t.Fatalf("fetch = %q, %v", fetched.Bytes, e)
			}
		})
	}
}

func TestTranscriptRecordsFailedToolCalls(t *testing.T) {
	s, ctx, caller := transcriptCaller(t)
	now := s.now().UTC().Format(time.RFC3339Nano)
	old := s.now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	call := `{"type":"message","timestamp":"` + now + `","message":{"role":"assistant","model":"gpt-x","content":[{"type":"toolCall","id":"c1","name":"read","arguments":{"path":"gone.md"}}]}}` + "\n"
	result := `{"type":"message","timestamp":"` + now + `","message":{"role":"toolResult","toolCallId":"c1","toolName":"read","isError":true,"content":[{"type":"text","text":"ENOENT: gone.md"}]}}` + "\n"
	stale := `{"type":"message","timestamp":"` + old + `","message":{"role":"toolResult","toolCallId":"c0","toolName":"bash","isError":true,"content":[{"type":"text","text":"old"}]}}` + "\n"
	// The call and its result arrive in separate appends, as they do while a tool runs.
	if _, e := appendTranscript(s, ctx, caller, "s.jsonl", 0, stale+call); e != nil {
		t.Fatal(e)
	}
	if _, e := appendTranscript(s, ctx, caller, "s.jsonl", int64(len(stale+call)), result); e != nil {
		t.Fatal(e)
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		t.Fatal(err)
	}
	got := eventsOf[contract.ToolFailed](t, s, ctx, session.Room)
	want := contract.ToolFailed{Session: caller.Session, Tool: "read", Model: "gpt-x", Args: `{"path":"gone.md"}`, Error: "ENOENT: gone.md"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// promptUpdateLine is a prompt update as PiG writes it to the session file.
func promptUpdateLine(t *testing.T, at time.Time, content string, sections map[string]string) string {
	t.Helper()
	line, err := json.Marshal(map[string]any{"type": "custom_message", "id": "cu", "timestamp": at.UTC().Format(time.RFC3339Nano), "customType": "context_update",
		"content": "[Context update]\n" + content + "\n[/Context update]", "display": false, "details": map[string]any{"sections": sections}})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

func TestTranscriptRecordsPromptUpdates(t *testing.T) {
	s, ctx, caller := transcriptCaller(t)
	var seq int64
	if err := s.store.Read().QueryRowContext(ctx, "SELECT seq FROM deliveries WHERE to_kind='session' AND to_id=? LIMIT 1", caller.Session).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE deliveries SET turn='turn_a' WHERE to_kind='session' AND to_id=? AND seq=?", caller.Session, seq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now := s.now()
	other := `{"type":"message","timestamp":"` + now.UTC().Format(time.RFC3339Nano) + `","message":{"role":"user","deliveryId":"0"}}` + "\n"
	// Neither an update sent again from long ago nor one of only volatile sections reports anything.
	stale := promptUpdateLine(t, now.Add(-time.Hour), "Removed section dyna_room.", map[string]string{})
	volatile := promptUpdateLine(t, now, "Changed section dyna_time:\n@@ -1,1 +1,1 @@\n-a\n+b", map[string]string{"dyna_time": "b"})
	update := promptUpdateLine(t, now, "Changed section dyna_time:\n@@ -1,1 +1,1 @@\n-a\n+b\n\nChanged section project_context:\n@@ -1,2 +1,2 @@\n # Rules\n-old\n+new\n+more\n\nRemoved section dyna_room.",
		map[string]string{"dyna_time": "b", "project_context": "# Rules\nnew\nmore"})
	input := fmt.Sprintf(`{"type":"message","timestamp":"%s","message":{"role":"user","deliveryId":"%d"}}`+"\n", now.UTC().Format(time.RFC3339Nano), seq)
	head := stale + other + volatile + other
	// The update and the input it goes with arrive in separate appends.
	if _, e := appendTranscript(s, ctx, caller, "s.jsonl", 0, head+update); e != nil {
		t.Fatal(e)
	}
	if _, e := appendTranscript(s, ctx, caller, "s.jsonl", int64(len(head+update)), input); e != nil {
		t.Fatal(e)
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		t.Fatal(err)
	}
	got := eventsOf[contract.SessionPromptUpdated](t, s, ctx, session.Room)
	want := []contract.PromptSectionChange{
		{Name: "project_context", Change: contract.PromptSectionChanged, Added: 2, Removed: 1, Diff: "@@ -1,2 +1,2 @@\n # Rules\n-old\n+new\n+more"},
		{Name: "dyna_room", Change: contract.PromptSectionRemoved},
	}
	if len(got) != 1 || got[0].Session != caller.Session || got[0].Turn != "turn_a" || len(got[0].Sections) != 2 || got[0].Sections[0] != want[0] || got[0].Sections[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
	// The turn starts at the update, so the turn's page shows it.
	ranges, err := s.store.TranscriptTurnRanges(ctx, caller.Session, "turn_a")
	if err != nil || len(ranges) != 1 || ranges[0].Start != int64(len(head)) {
		t.Fatalf("ranges=%+v err=%v, want start %d", ranges, err, len(head))
	}
}

func TestHeadTailKeepsTheEndOfALongError(t *testing.T) {
	long := strings.Repeat("o", 900) + " Script error: SyntaxError"
	got := headTail(long, 300)
	if !strings.HasSuffix(got, "Script error: SyntaxError") || !strings.HasPrefix(got, "ooo") || len([]rune(got)) != 603 {
		t.Fatalf("%d %q", len([]rune(got)), got)
	}
	if headTail("short", 300) != "short" {
		t.Fatal("short changed")
	}
}

func TestTranscriptCommentaryRewind(t *testing.T) {
	k, _ := workerTalk(t)
	k.say("m1", "@joined-later check", "toolUse", true)
	k.say("m2", "Done", "stop", false)
	helper := addSession(t, k.s, k.ctx, k.room, ownerCaller, "joined-later")
	const path = "sessions/a.jsonl"
	if err := os.Truncate(filepath.Join(transcripts(t, k.s, k.ctx, k.caller), path), 1); err != nil {
		t.Fatal(err)
	}
	end := int64(len(k.sent))
	if resp, p := appendTranscript(k.s, k.ctx, k.caller, path, end, "\n"); p != nil || resp.AckedOffset != 0 {
		t.Fatal(resp, p)
	}
	if resp, p := appendTranscript(k.s, k.ctx, k.caller, path, 0, k.sent+"\n"); p != nil || resp.AckedOffset != end+1 {
		t.Fatal(resp, p)
	}
	k.end(contract.TurnCompleted, "Done")
	page, p := k.s.TranscriptCommentary(k.ctx, ownerCaller, contract.TranscriptCommentaryRequest{Room: k.room})
	if p != nil || len(page.Items) != 1 || page.Items[0].Text != "@joined-later check" {
		t.Errorf("rewound commentary: %+v, %v", page, p)
	}
	k.wants(helper)
}
