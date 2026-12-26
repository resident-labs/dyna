package shell

import (
	"context"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// notifyEvery is how long a script's notify texts are collected after one was sent.
const notifyEvery = time.Minute

// followLimit is how long a script's call waits in all while the script waits for another job.
const followLimit = 5 * time.Minute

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

// ScriptJob is Job for a script, given its out. The job's own notice waits for the script: once the script has read the end,
// its answer says so, and the job does not wake the agent as well.
func (s *Server) ScriptJob(ctx context.Context, out io.Writer, call JobCall) (any, error) {
	script := out.(*job)
	j, ok := s.find(call.Job)
	if call.Action != "output" || !ok || j == script {
		return s.Job(ctx, call)
	}
	j.mu.Lock()
	follows := !j.finished
	if follows && !slices.Contains(j.followers, script) {
		j.followers = append(j.followers, script)
	}
	j.mu.Unlock()
	script.mu.Lock()
	if follows {
		script.follows = j
	}
	script.asking++
	script.mu.Unlock()
	answer := s.awaitOutput(ctx, j, false)
	j.mu.Lock()
	followed, ends := slices.Contains(j.followers, script), slices.Clone(j.ends)
	j.mu.Unlock()
	script.mu.Lock()
	defer script.mu.Unlock()
	script.asking--
	if followed && !answer.Running && !slices.Contains(script.ends, j) {
		script.ends = append(append(script.ends, j), ends...)
	}
	return answer, nil
}

// waitsFor is the running job that a script asked for last, or nil, and whether all the script does now is wait for it, by
// reading its output or sleeping.
func (j *job) waitsFor() (other *job, waits bool) {
	j.mu.Lock()
	other, waits = j.follows, j.asking > 0 || j.awake.IsZero()
	j.mu.Unlock()
	if other == nil {
		return nil, false
	}
	select {
	case <-other.done:
		return nil, false
	default:
		return other, waits
	}
}

// tellEnds adds the ends the script has read to its output, so they reach the agent whatever the script prints. A read that is
// still open can bring another end later, which this answer does not name. The agent can read a failed job's output again.
func (j *job) tellEnds() {
	j.mu.Lock()
	j.told = slices.Clone(j.ends)
	j.mu.Unlock()
	for _, other := range j.told {
		again := ""
		other.mu.Lock()
		if other.end.Kind != contract.ShellJobExited || other.exit != 0 {
			other.read, again = 0, ". job output shows its output again"
		}
		other.mu.Unlock()
		_, _ = fmt.Fprintf(j, "[job %s: %s%s]\n", other.id, other.status(), again)
	}
}

// told waits a moment for the scripts that asked for the ended job, and says whether one of them brings its end to the agent.
func (s *Server) told(j *job) bool {
	j.mu.Lock()
	followers := slices.Clone(j.followers)
	j.mu.Unlock()
	if len(followers) == 0 {
		return false
	}
	limit := s.cfg.After(foregroundLimit)
	for _, script := range followers {
		select {
		case <-script.done:
		case <-limit:
			return false
		case <-s.closed:
			return false
		}
		script.mu.Lock()
		told := !script.stopped && slices.Contains(script.told, j)
		script.mu.Unlock()
		if told {
			return true
		}
	}
	return false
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
