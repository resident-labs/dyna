package pig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestCodemodeTranscript(t *testing.T) {
	code := strings.Repeat("x", 9000)
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}` + "\n" +
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"codemode","arguments":{"code":"` + code + `"}},{"type":"toolCall","id":"empty","name":"codemode","arguments":{"code":"ok"}}]}}` + "\n" +
		`{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":"` + strings.Repeat("o", 1100) + `"}],"details":{"calls":[{"name":"read","args":"{\"path\":\"/tmp/a\"}","status":"error","durationMs":42,"error":"token=secretvalue123456"}]}}}` + "\n" +
		`{"type":"message","message":{"role":"toolResult","toolCallId":"empty","content":[]}}` + "\n"
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t"}
	items, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 0, 10)
	if err != nil || len(items) != 2 || !items[0].More || len(items[0].Script) != 8192 || len(items[0].Calls) != 1 || items[0].Calls[0].Target != "a" || items[0].Calls[0].Status != contract.TranscriptCallError || *items[0].Calls[0].DurationMs != 42 || strings.Contains(items[0].Calls[0].Error, "secretvalue") || len(items[1].Calls) != 0 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	full, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "call", 0, 10)
	if err != nil || len(full) != 1 || full[0].Script != code || len(full[0].Output) != 1100 {
		t.Fatalf("full item unavailable: %+v %v", full, err)
	}
}

func TestExecIsAScriptRow(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"exec","arguments":{"code":"text(1)","title":"Count"}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":"1"}],"details":{"calls":[{"name":"dyna.pr.open","args":"{\"title\":\"Fix\"}","status":"ok","durationMs":4}]}}}
`
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", "", 0, 10)
	if err != nil || len(items) != 1 || items[0].Tool != "codemode" || items[0].Script != "text(1)" || items[0].Title != "Count" || len(items[0].Calls) != 1 || items[0].Calls[0].Tool != "dyna.pr.open" || items[0].Calls[0].Target != "Fix" {
		t.Fatalf("%+v %v", items, err)
	}
}

func TestExecOfACommandIsAShellRow(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"exec","arguments":{"cmd":"df -h","title":"Check the disk","host":"desktop"}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":"1"}],"details":{"calls":[{"name":"bash","args":"{}","status":"ok","durationMs":4}]}}}
`
	// An older box ran it as a script, whose one call the row leaves out.
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", "", 0, 10)
	if err != nil || len(items) != 1 || items[0].Tool != "bash" || items[0].Script != "" || len(items[0].Calls) != 0 || items[0].Output != "1" || items[0].Arguments != `{"command":"df -h","description":"Check the disk","host":"desktop"}` {
		t.Fatalf("%+v %v", items, err)
	}
}

func TestTranscriptItemsMaskAndKeepToolIdentity(t *testing.T) {
	data := `{"type":"message","id":"m1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","deliveryId":"1","content":[{"type":"text","text":"wake"}]}}
{"type":"message","id":"m2","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"reason"},{"type":"text","text":"answer"},{"type":"toolCall","id":"call1","name":"bash","arguments":{"command":"token=secretvalue123456"}}]}}
{"type":"message","id":"m3","timestamp":"2026-01-01T00:00:02Z","message":{"role":"toolResult","toolCallId":"call1","content":[{"type":"text","text":"token=secretvalue123456"}]}}
`
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "turn_a"}, "test", "", 0, 64)
	if err != nil || len(items) != 3 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	if items[0].Kind != contract.TranscriptThinking || items[1].Kind != contract.TranscriptText || items[2].ID != "call1" || items[2].Turn != "turn_a" || strings.Contains(items[2].Arguments, "secretvalue") || strings.Contains(items[2].Output, "secretvalue") {
		t.Fatalf("items=%+v", items)
	}
}

func TestTranscriptMasksAcrossTheOutputPreviewBoundary(t *testing.T) {
	prefix := strings.Repeat("x", 1011) + " token="
	value := strings.Repeat("a1", 20)
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"bash","arguments":{}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":"` + prefix + value + `"},{"type":"text","text":"key=` + value + `"}]}}
`
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t"}
	want := prefix + "[masked]\nkey=[masked]"
	preview, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 0, 10)
	if err != nil || len(preview) != 1 || !preview[0].More || preview[0].Output != want[:1024] {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	full, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "call", 0, 10)
	if err != nil || len(full) != 1 || full[0].More || full[0].Output != want {
		t.Fatalf("full=%+v err=%v", full, err)
	}
}

func TestTranscriptShowsACompactionInItsTurn(t *testing.T) {
	data := `{"type":"message","id":"m1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","deliveryId":"1","content":[{"type":"text","text":"wake"}]}}
{"type":"message","id":"m2","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}
{"type":"compaction","id":"c1","timestamp":"2026-01-01T00:12:00Z","summary":"the story so far","firstKeptEntryId":"m2","tokensBefore":153000}
`
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "turn_a"}, "s.jsonl", "", 0, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("items %+v: %v", items, err)
	}
	got := items[1]
	if got.Kind != contract.TranscriptCompaction || got.Turn != "turn_a" || got.Tokens != 153000 || got.Text != "" {
		t.Fatalf("item %+v", got)
	}
}

func TestTranscriptEditAppliedDiffPreviewAndFull(t *testing.T) {
	patch := strings.Repeat("x", 9000) + " token=secretvalue123456"
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"m","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"edit","arguments":{}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":"done"}],"details":{"diff":"` + patch + `"}}}
`
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t"}
	preview, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 0, 10)
	if err != nil || len(preview) != 1 || !preview[0].More || len(preview[0].Diff) != 8192 {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	full, _, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "call", 0, 10)
	if err != nil || len(full) != 1 || len(full[0].Diff) <= 8192 || strings.Contains(full[0].Diff, "secretvalue") {
		t.Fatalf("full diff not available or masked: err=%v", err)
	}
}

func TestTranscriptDiffOnlyForSuccessfulFileTools(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"m","message":{"role":"assistant","content":[{"type":"toolCall","id":"write","name":"write"},{"type":"toolCall","id":"bash","name":"bash"},{"type":"toolCall","id":"failed","name":"edit"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"write","content":[],"details":{"diff":"+new"}}}
{"type":"message","message":{"role":"toolResult","toolCallId":"bash","content":[],"details":{"diff":"+unrelated"}}}
{"type":"message","message":{"role":"toolResult","toolCallId":"failed","isError":true,"content":[],"details":{"diff":"+not applied"}}}
`
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", "", 0, 10)
	if err != nil || len(items) != 3 || items[0].Diff != "+new" || items[1].Diff != "" || items[2].Diff != "" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
}

func TestTranscriptReportsOversizedRecord(t *testing.T) {
	user := `{"type":"message","message":{"role":"user","deliveryId":"1"}}` + "\n"
	oversized := strings.Repeat("x", 80) + "\n"
	items, _, _, err := readTranscript(strings.NewReader(user+oversized), map[contract.DeliverySeq]contract.TurnID{1: "turn_a"}, "file", "", 0, 64, 70)
	if err != nil || len(items) != 1 || items[0].Kind != contract.TranscriptTooLarge || items[0].Bytes != int64(len(oversized)) || items[0].Turn != "turn_a" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
}

func TestTranscriptItemIndexContinuesInOrder(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"m","message":{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"},{"type":"text","text":"c"}]}}
`
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t"}
	first, _, more, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 0, 2)
	if err != nil || !more || len(first) != 2 || first[1].Text != "b" {
		t.Fatalf("first=%+v more=%v err=%v", first, more, err)
	}
	next, _, more, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 2, 2)
	if err != nil || more || len(next) != 1 || next[0].Text != "c" {
		t.Fatalf("next=%+v more=%v err=%v", next, more, err)
	}
}

func TestTranscriptBoundsToolIdentity(t *testing.T) {
	id := strings.Repeat("x", 200000)
	name := strings.Repeat("n", 200000)
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"` + id + `","name":"` + name + `"}]}}
`
	items, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", "", 0, 1)
	if err != nil || len(items) != 1 || len(items[0].ID) > 256 || len(items[0].Tool) > 256 {
		t.Fatalf("item identity was not bounded: %v", err)
	}
	full, _, _, err := ReadTranscript(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, "x", items[0].ID, 0, 1)
	if err != nil || len(full) != 1 || full[0].ID != items[0].ID {
		t.Fatalf("stable item lookup failed: %v", err)
	}
}

func TestTranscriptPlacesSteerWhereItWasRead(t *testing.T) {
	data := `{"type":"message","id":"u1","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"a1","message":{"role":"assistant","content":[{"type":"toolCall","id":"before","name":"bash","arguments":{}}]}}
{"type":"message","id":"r1","message":{"role":"toolResult","toolCallId":"before","content":[]}}
{"type":"message","id":"u2","message":{"role":"user","deliveryId":"2"}}
{"type":"message","id":"u3","message":{"role":"user","deliveryId":"3"}}
{"type":"message","id":"a2","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}
`
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t", 2: "t", 3: "t"}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	// Delivery 3 is a machine wake: it shows nothing, and the turn goes on.
	r := TranscriptReader{Dir: dir, Acked: map[string]int64{"a.jsonl": int64(len(data))}, Steers: map[contract.DeliverySeq]bool{2: true}}
	items, seen, more, err := r.ReadRecent("a.jsonl", 0, nil, deliveries, 64)
	if err != nil || more || seen != 3 || len(items) != 3 {
		t.Fatalf("items=%+v seen=%d more=%v err=%v", items, seen, more, err)
	}
	if items[0].ID != "before" || items[1].Kind != contract.TranscriptSteer || items[1].ID != "steer:2" || items[1].Delivery != 2 || items[1].Index != 1 || items[1].Turn != "t" || items[2].Text != "answer" || items[2].Index != 2 {
		t.Fatalf("order: %+v", items)
	}
	full, _, _, err := r.Read("a.jsonl", 0, nil, deliveries, "steer:2", 0, 1)
	if err != nil || len(full) != 1 || full[0].Delivery != 2 {
		t.Fatalf("full=%+v err=%v", full, err)
	}
	// A page past the steer keeps the same indexes, so pages merge in order.
	next, _, _, err := r.Read("a.jsonl", 0, nil, deliveries, "", 2, 10)
	if err != nil || len(next) != 1 || next[0].Index != 2 {
		t.Fatalf("next=%+v err=%v", next, err)
	}
	plain, seen, _, err := ReadTranscript(strings.NewReader(data), deliveries, "x", "", 0, 64)
	if err != nil || seen != 2 || len(plain) != 2 {
		t.Fatalf("with nothing to place, plain=%+v seen=%d err=%v", plain, seen, err)
	}
}

func TestTranscriptRecentKeepsFinalText(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","deliveryId":"1"}}` + "\n" + `{"type":"message","id":"final","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}` + "\n"
	data += strings.Repeat(`{"type":"message","id":"tool","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"read","arguments":{}}]}}`+"\n", 300)
	items, seen, more, err := readTranscriptMode(strings.NewReader(data), map[contract.DeliverySeq]contract.TurnID{1: "t"}, nil, "file", "", 0, 256, 16<<20, recentItems)
	if err != nil || !more || seen != 301 || len(items) != 256 || items[0].Text != "answer" || items[0].Index != 0 {
		t.Fatalf("seen=%d more=%v count=%d error=%v", seen, more, len(items), err)
	}
}
