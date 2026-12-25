package shell

import (
	"strings"
	"testing"
)

func TestFormatResultIncludesTimingWhenRunning(t *testing.T) {
	text, _, err := FormatResult(Result{
		Job:            "job_123",
		Running:        true,
		Status:         "running",
		ElapsedSeconds: 130,
		TimeoutSeconds: 600,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "[job job_123 (2m10s / 10m0s)]") {
		t.Fatalf("got %q, want elapsed and timeout", text)
	}

	noLimit, _, err := FormatResult(Result{
		Job:            "job_456",
		Running:        true,
		Status:         "running",
		ElapsedSeconds: 45,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(noLimit, "[job job_456 (45s) is still running.") {
		t.Fatalf("got %q, want elapsed without timeout", noLimit)
	}
}

func TestFormatJobsIncludesTiming(t *testing.T) {
	text, _, err := FormatJobs(Jobs{Jobs: []Listed{
		{Job: "job_a", Status: "running", Command: "make test", ElapsedSeconds: 75, TimeoutSeconds: 600},
		{Job: "job_b", Status: "exit 0", Command: "echo ok", ElapsedSeconds: 5, TimeoutSeconds: 600},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "job_a\trunning (1m15s / 10m0s)\tmake test") {
		t.Fatalf("got %q", text)
	}
	if !strings.Contains(text, "job_b\texit 0\techo ok") {
		t.Fatalf("got %q", text)
	}
}

// A workflow worker is never told Dyna wakes it: nothing does.
func TestAWorkersJobTextsSayJobOutputWaits(t *testing.T) {
	moved, _, err := FormatResult(Result{Job: "job_111111111111", Running: true, Status: "running", Waits: true}, true)
	if err != nil || !strings.Contains(moved, WorkerMovedNote) || strings.Contains(moved, "wake") {
		t.Fatalf("%q, %v", moved, err)
	}
	running, _, err := FormatResult(Result{Job: "job_111111111111", Running: true, Status: "running", Waits: true}, false)
	if err != nil || strings.Contains(running, "wake") {
		t.Fatalf("%q, %v", running, err)
	}
}

func TestFormatJobsGivesEachJobOneShortLine(t *testing.T) {
	script := "cat > main.go <<'E'\n" + strings.Repeat("package main\n", 500) + "E"
	text, structured, err := FormatJobs(Jobs{Jobs: []Listed{
		{Job: "job_a", Status: "exit 0", Command: script, Description: "Write the program"},
		{Job: "job_b", Status: "exit 1", Command: script},
		{Job: "job_c", Status: "running", Command: script, Description: "Build it", Host: "h"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(text, "\n")
	if len(lines) != 3 || lines[0] != "job_c\trunning\ton h: Build it" || lines[1] != "job_a\texit 0\tWrite the program" ||
		!strings.HasPrefix(lines[2], "job_b\texit 1\tcat > main.go <<'E' package main") || len(lines[2]) > 150 {
		t.Fatalf("got %q", text)
	}
	if strings.Count(string(structured), "package main") != 1500 {
		t.Fatal("the structured list lost a command")
	}
}
