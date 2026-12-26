package shell

import (
	"context"
	"io"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A script that waits for a job stays in front until the job ends, and then the job's own end wakes nobody. The end is always in
// the script's answer. A job whose end reaches the agent no other way sends its notice.
func TestAScriptWaitsForAJob(t *testing.T) {
	const never = time.Hour
	poll := func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID) {
		for {
			answer, err := s.ScriptJob(ctx, out, JobCall{Action: "output", Job: id})
			if err != nil || !answer.(Result).Running || ctx.Err() != nil {
				return
			}
			// As a script's clock.sleep does.
			Sleeping(out, true)
			time.Sleep(3 * time.Second)
			Sleeping(out, false)
		}
	}
	for _, tt := range []struct {
		name   string
		runs   time.Duration // the job, from the script's start
		script func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID)
		front  time.Duration // when the script's call answers
		moved  bool          // whether the script went to the background
		quiet  bool          // whether the job's end sends no notice
	}{
		{name: "reads until the end", runs: 2 * time.Minute, script: poll, front: 2 * time.Minute, quiet: true},
		{name: "reads the end after a sleep", runs: 100 * time.Second, front: 110 * time.Second, quiet: true, script: func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID) {
			_, _ = s.ScriptJob(ctx, out, JobCall{Action: "output", Job: id})
			Sleeping(out, true)
			time.Sleep(80 * time.Second)
			Sleeping(out, false)
			_, _ = s.ScriptJob(ctx, out, JobCall{Action: "output", Job: id})
		}},
		{name: "ends before the job", runs: 50 * time.Second, front: 30 * time.Second, script: func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID) {
			_, _ = s.ScriptJob(ctx, out, JobCall{Action: "output", Job: id})
		}},
		{name: "looks once and does something else", runs: 45 * time.Second, front: 30 * time.Second, moved: true, script: func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID) {
			short, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			_, _ = s.ScriptJob(short, out, JobCall{Action: "output", Job: id})
			time.Sleep(2 * time.Minute)
		}},
		{name: "goes on long after the job", runs: 40 * time.Second, front: 70 * time.Second, moved: true, script: func(ctx context.Context, s *Server, out io.Writer, id contract.ShellJobID) {
			poll(ctx, s, out, id)
			time.Sleep(10 * time.Minute)
		}},
		{name: "waits past the longest wait", runs: 6 * time.Minute, script: poll, front: followLimit, moved: true, quiet: true},
		{name: "waits for a job that never ends", runs: never, script: poll, front: followLimit, moved: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				proc := &fakeProc{exit: make(chan int, 1), signals: make(chan syscall.Signal, 4), killOn: syscall.SIGTERM}
				reports := make(chan contract.ShellJobEndedRequest, 4)
				s := New(Config{After: time.After,
					Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
					start:  func(_, _, _ string, _ io.Writer) (process, error) { return proc, nil },
				})
				build, err := s.Run(t.Context(), Run{Command: "make"})
				if err != nil || !build.Running {
					t.Fatalf("run = %+v, %v", build, err)
				}
				if tt.runs != never {
					time.AfterFunc(tt.runs, func() { proc.exit <- 0 })
				}
				started := time.Now()
				answer, err := s.Run(t.Context(), Run{Command: "script", Script: func(ctx context.Context, out io.Writer) int {
					tt.script(ctx, s, out, build.Job)
					return 0
				}})
				if err != nil || answer.Running != tt.moved {
					t.Fatalf("script = %+v, %v", answer, err)
				}
				// A read ends up to a second after the job.
				if took := time.Since(started); took < tt.front || took > tt.front+4*time.Second {
					t.Fatalf("answered after %s, want %s", took, tt.front)
				}
				line := "[job " + string(build.Job) + ": exit 0]"
				if !tt.moved && tt.quiet && (!strings.Contains(answer.Output, line) || !answer.WakeSkipped) {
					t.Fatalf("answer = %+v", answer)
				}
				if tt.runs == never {
					s.Close()
					proc.exit <- 0
					return
				}
				for range 2 {
					report := <-reports
					if report.Job != build.Job {
						if tt.moved && tt.quiet && !strings.Contains(report.Tail, line) {
							t.Fatalf("the script's own notice: %+v", report)
						}
						if !tt.moved {
							t.Fatalf("a script that answered in front sent %+v", report)
						}
						continue
					}
					if report.Silent != tt.quiet {
						t.Fatalf("silent = %v, want %v", report.Silent, tt.quiet)
					}
					if !tt.moved {
						break
					}
				}
				synctest.Wait()
				s.Close()
			})
		})
	}
}

// While a job's notice waits for the script, the box still names the job, as the engine counts it until the notice comes. The
// agent can read a failed job's output that the script did not print. A read that outlives the script tells nobody anything.
func TestAHeldNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proc := &fakeProc{exit: make(chan int, 1), signals: make(chan syscall.Signal, 4), killOn: syscall.SIGTERM}
		reports := make(chan contract.ShellJobEndedRequest, 4)
		s := New(Config{After: time.After,
			Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
			start: func(_, _, _ string, out io.Writer) (process, error) {
				_, err := io.WriteString(out, "it broke\n")
				return proc, err
			},
		})
		defer s.Close()
		build, err := s.Run(t.Context(), Run{Command: "make"})
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(10*time.Second, func() { proc.exit <- 1 })
		time.AfterFunc(15*time.Second, func() {
			if running, _ := s.Running(); len(running) != 2 {
				t.Errorf("running = %v", running)
			}
		})
		answer, err := s.Run(t.Context(), Run{Command: "script", Script: func(ctx context.Context, out io.Writer) int {
			_, _ = s.ScriptJob(ctx, out, JobCall{Action: "output", Job: build.Job})
			time.Sleep(10 * time.Second)
			return 0
		}})
		if err != nil || !strings.Contains(answer.Output, ": exit 1. job output shows its output again]") {
			t.Fatalf("script = %+v, %v", answer, err)
		}
		if report := <-reports; report.Job != build.Job || !report.Silent {
			t.Fatalf("report = %+v", report)
		}
		synctest.Wait()
		if running, _ := s.Running(); len(running) != 0 {
			t.Fatalf("running = %v", running)
		}
		again, err := s.Job(t.Context(), JobCall{Action: "output", Job: build.Job})
		if err != nil || again.(Result).Output != "it broke\n" {
			t.Fatalf("again = %+v, %v", again, err)
		}
	})
}

func TestAReadThatOutlivesItsScriptSilencesNothing(t *testing.T) {
	s := New(Config{After: time.After})
	ended := &job{id: "job_1", finished: true, end: &contract.ShellJobEnd{Kind: contract.ShellJobExited}}
	script := &job{id: "job_2", done: make(chan struct{}), now: time.Now}
	ended.followers = []*job{script}
	script.tellEnds()
	close(script.done)
	script.ends = append(script.ends, ended) // the open read returns now
	if s.told(ended) {
		t.Fatal("the script's answer does not name the job")
	}
}

// A stopped script brings nothing to the agent, so the job it had read sends its notice.
func TestAStoppedScriptLeavesTheJobsNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proc := &fakeProc{exit: make(chan int, 1), signals: make(chan syscall.Signal, 4), killOn: syscall.SIGTERM}
		reports := make(chan contract.ShellJobEndedRequest, 4)
		s := New(Config{After: time.After,
			Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
			start:  func(_, _, _ string, _ io.Writer) (process, error) { return proc, nil },
		})
		defer s.Close()
		build, err := s.Run(t.Context(), Run{Command: "make"})
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(10*time.Second, func() { proc.exit <- 0 })
		time.AfterFunc(15*time.Second, func() { s.StepAside(contract.Interrupt{Kind: contract.InterruptOwner}) })
		script, err := s.Run(t.Context(), Run{Command: "script", Script: func(ctx context.Context, out io.Writer) int {
			_, _ = s.ScriptJob(ctx, out, JobCall{Action: "output", Job: build.Job})
			<-ctx.Done()
			return 0
		}})
		if err != nil || !script.Running {
			t.Fatalf("script = %+v, %v", script, err)
		}
		if _, err := s.Job(t.Context(), JobCall{Action: "stop", Job: script.Job}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if report := <-reports; report.Silent != (report.Job == script.Job) {
				t.Fatalf("report = %+v", report)
			}
		}
	})
}
