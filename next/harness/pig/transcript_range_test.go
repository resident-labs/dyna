package pig

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestTranscriptRangeReadsOnlyAcknowledgedBytes(t *testing.T) {
	dir := t.TempDir()
	first := `{"type":"message","message":{"role":"user","deliveryId":"1"}}
{"type":"message","id":"m1","message":{"role":"assistant","content":[{"type":"text","text":"visible"}]}}
`
	extra := `{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"text","text":"uncommitted"}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(first+extra), 0600); err != nil {
		t.Fatal(err)
	}
	reader := TranscriptReader{Dir: dir, Acked: map[string]int64{"file": int64(len(first))}}
	items, _, _, err := reader.Read("file", 0, nil, map[contract.DeliverySeq]contract.TurnID{1: "t"}, "", 0, 6)
	if err != nil || len(items) != 1 || items[0].Text != "visible" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	items, _, _, err = reader.Read("unknown", 0, nil, nil, "", 0, 6)
	if err != nil || len(items) != 0 {
		t.Fatalf("unknown items=%+v err=%v", items, err)
	}
}

// The failed attempt is one marker, followed by the last text at index 3.
// That text stays pinned even when the recent window moves past it.
func TestTranscriptPositionsMatchRecentWithoutReturningContent(t *testing.T) {
	data := failedAttemptRecords + sampleUpdate(t) + `{"type":"message","id":"steer","timestamp":"2026-11-04T13:02:00Z","message":{"role":"user","deliveryId":"2"}}
{"type":"message","id":"work","timestamp":"2026-11-04T13:03:00Z","message":{"role":"assistant","content":[{"type":"text","text":""},{"type":"thinking","thinking":"private"},{"type":"toolCall","id":"tool","name":"codemode","arguments":{"code":"private"}}]}}
{"type":"message","id":"result","timestamp":"2026-11-04T13:04:00Z","message":{"role":"toolResult","toolCallId":"tool","content":[{"type":"text","text":"private"}]}}
{"type":"compaction","id":"end","timestamp":"2026-11-04T13:05:00Z","tokensBefore":123}
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	reader := TranscriptReader{Dir: dir, Acked: map[string]int64{"file": int64(len(data))}, Steers: map[contract.DeliverySeq]bool{2: true}}
	deliveries := map[contract.DeliverySeq]contract.TurnID{1: "t", 2: "t"}
	for _, limit := range []int{3, 64} {
		recent, total, more, err := reader.ReadRecent("file", 0, nil, deliveries, limit)
		if err != nil || total != 9 || len(recent) != min(total, limit) || limit == 3 && recent[0].Index != 3 {
			t.Fatalf("recent: total=%d items=%+v err=%v", total, recent, err)
		}
		positions, seen, overflow, err := reader.ReadPositions("file", 0, nil, deliveries, limit)
		if err != nil || seen != total || overflow != more || len(positions) != len(recent) {
			t.Fatalf("positions: total=%d more=%t count=%d err=%v", seen, overflow, len(positions), err)
		}
		for i, item := range recent {
			want := TranscriptItem{TranscriptItem: contract.TranscriptItem{Index: item.Index, Kind: item.Kind, At: item.At}}
			if !reflect.DeepEqual(positions[i], want) {
				t.Errorf("position %d (limit %d) differs or contains display data", i, limit)
			}
		}
	}
}
