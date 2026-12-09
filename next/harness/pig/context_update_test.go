package pig

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// contextUpdateLine is a session file line as PiG writes one (coding/session_context_updates.go contextUpdate, stored by
// AppendCustomMessageEntry): a changed section as hunks, a new one whole, and a removed one by name.
func contextUpdateLine(t *testing.T, id, at, content string, sections map[string]string) string {
	t.Helper()
	line, err := json.Marshal(map[string]any{"type": "custom_message", "id": id, "parentId": "p", "timestamp": at, "customType": "context_update",
		"content": "[Context update]\n" + content + "\n[/Context update]", "display": false, "details": map[string]any{"sections": sections}})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

// The new section's text holds what reads as a header and a blank line; it is matched against the recorded sections.
const goalText = "Ship it.\n\nRemoved section dyna_room.\nChanged section x:"

func sampleUpdate(t *testing.T) string {
	return contextUpdateLine(t, "cu1", "2026-11-04T12:57:59Z",
		"Changed section project_context:\n@@ -1,3 +1,3 @@\n # Instructions\n-old rule\n+new rule\n \n\n"+
			"New section dyna_goal:\n"+goalText+"\n\n"+
			"Removed section dyna_room.",
		map[string]string{"project_context": "# Instructions\nnew rule\n", "dyna_goal": goalText})
}

func TestParseContextUpdateReadsEachChange(t *testing.T) {
	_, changes, ok := ParseContextUpdate([]byte(sampleUpdate(t)))
	if !ok || len(changes) != 3 {
		t.Fatalf("ok=%v changes=%+v", ok, changes)
	}
	want := []contract.PromptSectionChange{
		{Name: "project_context", Change: contract.PromptSectionChanged, Added: 1, Removed: 1, Diff: "@@ -1,3 +1,3 @@\n # Instructions\n-old rule\n+new rule\n "},
		{Name: "dyna_goal", Change: contract.PromptSectionAdded, Added: 4, Diff: "@@ -0,0 +1,4 @@\n+Ship it.\n+\n+Removed section dyna_room.\n+Changed section x:"},
		{Name: "dyna_room", Change: contract.PromptSectionRemoved},
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("change %d = %+v, want %+v", i, changes[i], want[i])
		}
	}
	for _, line := range []string{
		`{"type":"custom_message","customType":"other","content":"[Context update]\nRemoved section a.\n[/Context update]","details":{"sections":{}}}`,
		`{"type":"custom_message","customType":"context_update","content":"[Context update]\nRemoved section a.\n[/Context update]"}`,
		`{"type":"custom_message","customType":"context_update","content":"[Context update]\nsomething else\n[/Context update]","details":{"sections":{}}}`,
		`{"type":"custom_message","customType":"context_update","content":"[Context update]\nNew section a:\nnot the text\n[/Context update]","details":{"sections":{"a":"text"}}}`,
	} {
		if _, _, ok := ParseContextUpdate([]byte(line)); ok {
			t.Errorf("read as an update: %s", line)
		}
	}
}

func TestCutPromptDiffCutsAtALine(t *testing.T) {
	diff := "@@ -1,1 +1,900 @@\n" + strings.Repeat("+0123456789\n", 900)
	cut, did := CutPromptDiff(diff)
	if !did || len(cut) > contract.MaxPromptDiff || !strings.HasSuffix(cut, "+0123456789") {
		t.Fatalf("cut=%v len=%d tail=%q", did, len(cut), cut[len(cut)-20:])
	}
	if same, did := CutPromptDiff("@@ -1 +1 @@\n+x"); did || same != "@@ -1 +1 @@\n+x" {
		t.Fatalf("short diff changed: %q", same)
	}
}

func TestTranscriptShowsAPromptUpdateInTheTurnItCameBefore(t *testing.T) {
	records := `{"type":"message","id":"u0","timestamp":"2026-11-04T12:50:00Z","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"a0","timestamp":"2026-11-04T12:50:01Z","message":{"role":"assistant","content":[{"type":"text","text":"first"}]}}
` + sampleUpdate(t) + `{"type":"message","id":"u1","timestamp":"2026-11-04T12:58:00Z","message":{"role":"user","deliveryId":"2"}}
{"type":"message","id":"a1","timestamp":"2026-11-04T12:58:01Z","message":{"role":"assistant","content":[{"type":"text","text":"second"}]}}
`
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t1", 2: "t2"}
	items, seen, _, err := ReadTranscript(strings.NewReader(records), deliveries, "x", "", 0, 64)
	if err != nil || seen != 3 || len(items) != 3 {
		t.Fatalf("seen=%d items=%+v err=%v", seen, items, err)
	}
	update := items[1]
	if update.Kind != contract.TranscriptContext || update.Turn != "t2" || update.ID != "cu1" || update.Index != 1 || len(update.Sections) != 3 || update.At.IsZero() {
		t.Fatalf("update=%+v", update)
	}
	if items[0].Turn != "t1" || items[2].Turn != "t2" {
		t.Fatalf("items=%+v", items)
	}
	// A range that ends at the update, as the turn before reads it, leaves it out.
	before := records[:strings.Index(records, `{"type":"message","id":"u1"`)]
	items, _, _, err = ReadTranscript(strings.NewReader(before), deliveries, "x", "", 0, 64)
	if err != nil || len(items) != 1 || items[0].Text != "first" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	// A conversation read for a handoff has no prompt updates.
	history, err := ReadConversation(strings.NewReader(records), "x")
	if err != nil || len(history) != 2 || history[0].Text != "first" || history[1].Text != "second" {
		t.Fatalf("history=%+v err=%v", history, err)
	}
}

func TestTranscriptCutsALongPromptDiffUnlessItIsAskedFor(t *testing.T) {
	long := strings.Repeat("rule\n", 3000)
	line := contextUpdateLine(t, "cu1", "2026-11-04T12:57:59Z", "New section project_context:\n"+strings.TrimSuffix(long, "\n"), map[string]string{"project_context": strings.TrimSuffix(long, "\n")})
	records := line + `{"type":"message","id":"u1","timestamp":"2026-11-04T12:58:00Z","message":{"role":"user","deliveryId":"1"}}` + "\n"
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t"}
	items, _, _, err := ReadTranscript(strings.NewReader(records), deliveries, "x", "", 0, 64)
	if err != nil || len(items) != 1 || !items[0].More || len(items[0].Sections[0].Diff) > contract.MaxPromptDiff || items[0].Sections[0].Added != 3000 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	items, _, _, err = ReadTranscript(strings.NewReader(records), deliveries, "x", "cu1", 0, 64)
	if err != nil || len(items) != 1 || items[0].More || len(items[0].Sections[0].Diff) < 3000*5 {
		t.Fatalf("full item: %d items, err=%v", len(items), err)
	}
}

func TestTranscriptLeavesOutAnUpdateOfOnlyVolatileSections(t *testing.T) {
	clock := contextUpdateLine(t, "cu1", "2026-11-04T12:57:59Z", "Changed section dyna_time:\n@@ -1,1 +1,1 @@\n-noon\n+one", map[string]string{"dyna_time": "one"})
	records := clock + `{"type":"message","id":"u1","timestamp":"2026-11-04T12:58:00Z","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"a1","timestamp":"2026-11-04T12:58:01Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
`
	items, seen, _, err := ReadTranscript(strings.NewReader(records), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", "", 0, 1)
	if err != nil || seen != 1 || len(items) != 1 || items[0].Text != "done" {
		t.Fatalf("seen=%d items=%+v err=%v", seen, items, err)
	}
}

// Each diff line is masked on its own: a line ending in "key:" keeps the next line, marker and all.
func TestAPromptDiffIsMaskedLineByLine(t *testing.T) {
	secret := "API_KEY=" + strings.Repeat("abcd1234", 3)
	line := contextUpdateLine(t, "cu1", "2026-11-04T12:57:59Z", "Changed section project_context:\n@@ -1,2 +1,2 @@\n Signing key:\n-/box/shared/keys/old.pem\n+"+secret, map[string]string{"project_context": "Signing key:\n" + secret + "\n"})
	_, changes, ok := ParseContextUpdate([]byte(line))
	if want := "@@ -1,2 +1,2 @@\n Signing key:\n-/box/shared/keys/old.pem\n+API_KEY=[masked]"; !ok || len(changes) != 1 || changes[0].Diff != want || changes[0].Added != 1 || changes[0].Removed != 1 {
		t.Fatalf("ok=%v changes=%+v, want diff %q", ok, changes, want)
	}
}
