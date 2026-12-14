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
