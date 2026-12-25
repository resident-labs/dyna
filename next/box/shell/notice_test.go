package shell

import (
	"context"
	"io"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A job that ends while job output waits for it is answered there, so its end is reported as silent. Any other end sends the notice.
func TestJobEndIsToldOnce(t *testing.T) {
	for _, tt := range []struct {
		name          string
		runs          time.Duration // after it moved to the background
		stop          time.Duration // when the reading turn is stopped, if at all
		read          bool
		answer, quiet bool // whether job output returns the end, and whether the end sends no notice
	}{
		{name: "ends during the wait", runs: 10 * time.Second, read: true, answer: true, quiet: true},
		{name: "ends after the wait", runs: outputWait + 10*time.Second, read: true},
		{name: "ends after the turn was stopped", runs: 10 * time.Second, stop: 5 * time.Second, read: true},
		{name: "nobody reads it", runs: 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				proc := &fakeProc{exit: make(chan int, 1), signals: make(chan syscall.Signal, 4), killOn: syscall.SIGTERM}
				reports := make(chan contract.ShellJobEndedRequest, 1)
				s := New(Config{
					After:  time.After,
					Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
					start:  func(_, _, _ string, _ io.Writer) (process, error) { return proc, nil },
				})
				moved, err := s.Run(context.Background(), Run{Command: "make"})
				if err != nil || !moved.Running {
					t.Fatalf("run = %+v, %v", moved, err)
				}
				time.AfterFunc(tt.runs, func() { proc.exit <- 0 })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tt.stop > 0 {
					time.AfterFunc(tt.stop, cancel)
				}
				if tt.read {
					answer, err := s.Job(ctx, JobCall{Action: "output", Job: moved.Job})
					if err != nil || answer.(Result).Running == tt.answer {
						t.Fatalf("output = %+v, %v", answer, err)
					}
				}
				if report := <-reports; report.Silent != tt.quiet {
					t.Fatalf("silent = %v, want %v", report.Silent, tt.quiet)
				}
			})
		})
	}
}
