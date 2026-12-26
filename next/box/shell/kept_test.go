package shell

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// keptBox is a box whose commands run for a minute, so each moves to the background.
func keptBox(dir string, reports chan contract.ShellJobEndedRequest) *Server {
	return New(Config{After: time.After, Keep: dir,
		Report: func(r contract.ShellJobEndedRequest) error { reports <- r; return nil },
		start: func(command, _, _ string, out io.Writer) (process, error) {
			proc := &fakeProc{exit: make(chan int, 1), signals: make(chan syscall.Signal, 4), killOn: syscall.SIGTERM}
			_, err := io.WriteString(out, command+" says ghp_"+strings.Repeat("a", 36)+"\n")
			time.AfterFunc(time.Minute, func() { proc.exit <- 3 })
			return proc, err
		}})
}

func TestAFinishedJobOutlivesTheBox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, reports := t.TempDir(), make(chan contract.ShellJobEndedRequest, 1)
		s := keptBox(dir, reports)
		moved, err := s.Run(t.Context(), Run{Command: "make", Description: "Build"})
		if err != nil || !moved.Running {
			t.Fatalf("run = %+v, %v", moved, err)
		}
		<-reports
		s.Close()

		next := keptBox(dir, reports)
		defer next.Close()
		if err := next.RestoreFinished(); err != nil {
			t.Fatal(err)
		}
		got, err := next.Job(t.Context(), JobCall{Action: "output", Job: moved.Job})
		if err != nil {
			t.Fatal(err)
		}
		if out := got.(Result); out.Running || out.Status != "exit 3" || *out.ExitCode != 3 || out.ElapsedSeconds != 60 || !strings.HasPrefix(out.Output, "make says ") || strings.Contains(out.Output, "ghp_a") {
			t.Fatalf("output = %+v", out)
		}
		if _, err := next.Job(t.Context(), JobCall{Action: "stop", Job: moved.Job}); err != nil {
			t.Fatal(err)
		}
		if view := next.View(true); len(view) != 1 || view[0].Running || view[0].Description != "Build" {
			t.Fatalf("view = %+v", view)
		}
		if running, _ := next.Running(); len(running) != 0 {
			t.Fatalf("running = %v", running)
		}
	})
}

func TestOnlyTheNewestFinishedJobsAreKeptOnDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, reports := t.TempDir(), make(chan contract.ShellJobEndedRequest, 1)
		s := keptBox(dir, reports)
		defer s.Close()
		var last contract.ShellJobID
		for i := range keepFinished + 3 {
			moved, err := s.Run(context.Background(), Run{Command: fmt.Sprint("make ", i)})
			if err != nil {
				t.Fatal(err)
			}
			<-reports
			last = moved.Job
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != keepFinished {
			t.Fatalf("%d files, %v", len(files), err)
		}
		if _, err := os.Stat(s.keptPath(last)); err != nil {
			t.Fatal(err)
		}
	})
}

// A power cut can leave a file that holds no whole job. It goes, and the other jobs stay.
func TestABrokenFileLosesNoOtherJob(t *testing.T) {
	for name, broken := range map[string]string{"empty": "", "half": `{"id":"job_bad","out`, "no end": `{"id":"job_bad"}`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir, reports := t.TempDir(), make(chan contract.ShellJobEndedRequest, 1)
				s := keptBox(dir, reports)
				moved, err := s.Run(t.Context(), Run{Command: "make"})
				if err != nil {
					t.Fatal(err)
				}
				<-reports
				s.Close()
				if err := os.WriteFile(s.keptPath("job_bad"), []byte(broken), 0o600); err != nil {
					t.Fatal(err)
				}
				next := keptBox(dir, reports)
				defer next.Close()
				if err := next.RestoreFinished(); err != nil {
					t.Fatal(err)
				}
				if _, ok := next.find(moved.Job); !ok || len(next.jobs) != 1 {
					t.Fatalf("%d jobs", len(next.jobs))
				}
				if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
					t.Fatalf("%v, %v", files, err)
				}
			})
		})
	}
}

// A restored job says when its output is not all there.
func TestAKeptJobSaysWhatItDropped(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{After: time.After, Keep: dir})
	j := &job{id: "job_1", output: []byte(strings.Repeat("line\n", outputLimit/5+100)), base: 10, end: &contract.ShellJobEnd{Kind: contract.ShellJobExited}}
	want := fmt.Sprintf("[%d bytes of earlier output were dropped]", 10+len(j.output)-outputLimit)
	if err := s.keep(j); err != nil {
		t.Fatal(err)
	}
	next := New(Config{After: time.After, Keep: dir})
	if err := next.RestoreFinished(); err != nil {
		t.Fatal(err)
	}
	if text, _ := next.jobs[0].unread(); !strings.HasPrefix(text, want) {
		t.Fatalf("%.80q, want %q", text, want)
	}
}

// A host run goes on without the box, and the engine gives it back under the same ID, so its end here is not its end.
func TestAJobCutOffByTheBoxIsNotKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s := New(Config{After: time.After, Keep: dir, Report: func(contract.ShellJobEndedRequest) error { return nil },
			Host: func(ctx context.Context, _ Run, _ io.Writer) (int, bool, *contract.Error) {
				<-ctx.Done()
				return 0, false, &contract.Error{Code: contract.ErrUnavailable, Message: "gone"}
			}})
		if moved, err := s.Run(t.Context(), Run{Command: "deploy", Host: "desktop"}); err != nil || !moved.Running {
			t.Fatalf("run = %+v, %v", moved, err)
		}
		s.Close()
		synctest.Wait()
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatalf("%v, %v", files, err)
		}
	})
}
