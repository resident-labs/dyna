package shell

import (
	"context"
	"io"
	"log"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// notifyEvery is how long a script's notify texts are collected after one was sent.
const notifyEvery = time.Minute

// Script is a job that runs in this process. It writes its output to out and returns its exit code; ctx ends when the job
// is stopped.
type Script func(ctx context.Context, out io.Writer) int

type scriptProcess struct {
	cancel context.CancelFunc
	done   chan struct{}
	code   int
}

func startScript(run Script, out io.Writer) *scriptProcess {
	ctx, cancel := context.WithCancel(context.Background())
	p := &scriptProcess{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		defer cancel()
		p.code = run(ctx, out)
	}()
	return p
}

func (p *scriptProcess) Wait() (int, string) {
	<-p.done
	return p.code, ""
}

func (p *scriptProcess) Signal(syscall.Signal) { p.cancel() }

func (p *scriptProcess) GroupAlive() bool { return false }

func (p *scriptProcess) Group() int { return 0 }

// Notify tells the agent something from a script, whose out it takes. While the script's call still waits, the text ends the
// wait and is in its answer. Later it is a message, and those within a minute of one arrive together.
func (s *Server) Notify(out io.Writer, text string) {
	j := out.(*job)
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.background {
		_, _ = j.writeLocked([]byte(text + "\n"))
		select {
		case j.noted <- struct{}{}:
		default:
		}
		return
	}
	j.notes = append(j.notes, text)
	if !j.noting {
		j.noting = true
		j.sending.Go(func() { s.sendNotes(j) })
	}
}

func (s *Server) sendNotes(j *job) {
	for {
		j.mu.Lock()
		text := Mask(strings.Join(j.notes, "\n"))
		j.notes = nil
		j.noting = text != ""
		j.mu.Unlock()
		if text == "" {
			return
		}
		if len(text) > OutputLimit {
			text = strings.ToValidUTF8(text[:OutputLimit], "") + "\n[cut]"
		}
		if err := s.cfg.Running(contract.ShellJobRunningRequest{Job: j.id, Description: j.description, Text: text}); err != nil {
			log.Printf("shell job %s: notify: %v", j.id, err)
		}
		select {
		case <-s.cfg.After(notifyEvery):
		case <-j.done:
		case <-s.closed:
			return
		}
	}
}

// Backgrounded says whether the script's call has already been answered, given the script's out.
func Backgrounded(out io.Writer) bool {
	j := out.(*job)
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.background
}

// Sleeping says whether a script does nothing but sleep, given its out. The agent hears that a script is still running only
// for the time it is not, so one that waits for something stays quiet and one stuck in a call is noticed.
func Sleeping(out io.Writer, asleep bool) {
	j := out.(*job)
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case asleep:
		j.awake = time.Time{}
	case j.awake.IsZero():
		j.awake = j.now()
	}
}
