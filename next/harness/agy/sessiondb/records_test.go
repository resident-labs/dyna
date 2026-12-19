package sessiondb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLatestCheckpoint(t *testing.T) {
	dir := t.TempDir()
	const file = "logs/transcript.jsonl"
	check := func(step int, ok bool) {
		t.Helper()
		if got, found := LatestCheckpoint(dir, sid); got != step || found != ok {
			t.Fatalf("checkpoint (%d,%v), want (%d,%v)", got, found, step, ok)
		}
	}
	check(0, false)
	const ignored = `{"step_index":8000,"source":"SYSTEM","type":"CHECKPOINT","status":"RUNNING"}
{"step_index":8001,"source":"SYSTEM","type":"CHECKPOINT","status":"FAILED"}
{"step_index":8002,"source":"USER","type":"USER_INPUT","status":"DONE","content":"CHECKPOINT"}
{"step_index":8003,"source":"SYSTEM","type":"GENERIC","status":"DONE","content":"CHECKPOINT"}
{"step_index":8004,"source":"USER","type":"CHECKPOINT","status":"DONE"}
{"step_index":-1,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}
{"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}
{"step_index":8500,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"
`
	write(t, dir, file, ignored)
	check(0, false)
	write(t, dir, file, `{"step_index":0,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}`)
	check(0, true)
	const first = `{"step_index":504,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}`
	write(t, dir, file, first+"\n")
	check(504, true)
	long := strings.Repeat("x", 180<<10)
	write(t, dir, file, `{"type":"GENERIC","content":"`+long+`"}
{"step_index":7114,"source":"SYSTEM","type":"CHECKPOINT","content":"`+long+`","status":"DONE"}
`+ignored+first)
	check(7114, true)
	path := filepath.Join(dir, filepath.Join(brain(sid)...), file)
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	check(0, false)
}

func BenchmarkLatestCheckpoint(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, filepath.Join(brain(sid, "logs", "transcript.jsonl")...))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		b.Fatal(err)
	}
	line := `{"type":"GENERIC","content":"` + strings.Repeat("x", 4064) + "\"}\n"
	data := strings.Repeat(line, 5120) + `{"step_index":7114,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		if step, ok := LatestCheckpoint(dir, sid); !ok || step != 7114 {
			b.Fatal(step, ok)
		}
	}
}
