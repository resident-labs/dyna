package shell

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// keptJob is a finished background job on the box's disk, so an agent still reads its output after a box update.
type keptJob struct {
	ID          contract.ShellJobID   `json:"id"`
	Command     string                `json:"command"`
	Description string                `json:"description,omitempty"`
	Host        contract.HostName     `json:"host,omitempty"`
	Timeout     int                   `json:"timeout,omitempty"`
	TimedOut    int                   `json:"timedOut,omitempty"`
	Started     time.Time             `json:"started"`
	Ended       time.Time             `json:"ended"`
	Exit        int                   `json:"exit"`
	End         *contract.ShellJobEnd `json:"end"`
	Output      string                `json:"output"`
}

// endedProcess stands for the process of a job that ended before the box restarted.
type endedProcess struct{ code int }

func (p endedProcess) Wait() (int, string)   { return p.code, "" }
func (p endedProcess) Signal(syscall.Signal) {}
func (p endedProcess) GroupAlive() bool      { return false }
func (p endedProcess) Group() int            { return 0 }

func (s *Server) keptPath(id contract.ShellJobID) string {
	return filepath.Join(s.cfg.Keep, string(id)+".json")
}

// keep writes a finished background job to disk, with its secrets masked, and drops the oldest over the limit.
func (s *Server) keep(j *job) error {
	j.mu.Lock()
	output := Mask(string(j.output)) // mask first: cutting first could split a token
	output = strings.ToValidUTF8(output[max(0, len(output)-outputLimit):], "")
	kept := keptJob{ID: j.id, Command: Mask(j.command), Description: j.description, Host: j.host, Timeout: j.timeout, TimedOut: j.timedOut,
		Started: j.started, Ended: j.ended, Exit: j.exit, End: j.end, Output: output}
	j.mu.Unlock()
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	s.keeping.Lock()
	defer s.keeping.Unlock()
	if err := os.MkdirAll(s.cfg.Keep, 0o700); err != nil {
		return err
	}
	// A box that stops during the write leaves no half job.
	part := s.keptPath(j.id) + ".part"
	if err := os.WriteFile(part, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(part, s.keptPath(j.id)); err != nil {
		return err
	}
	jobs, err := s.readKept()
	if err != nil {
		return err
	}
	for _, old := range jobs[:max(0, len(jobs)-keepFinished)] {
		if err := os.Remove(s.keptPath(old.ID)); err != nil {
			return err
		}
	}
	return nil
}

// readKept reads the kept jobs, the first to end first.
func (s *Server) readKept() ([]keptJob, error) {
	paths, err := filepath.Glob(filepath.Join(s.cfg.Keep, "job_*.json"))
	if err != nil {
		return nil, err
	}
	var jobs []keptJob
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var kept keptJob
		if err := json.Unmarshal(data, &kept); err != nil {
			return nil, err
		}
		jobs = append(jobs, kept)
	}
	slices.SortFunc(jobs, func(a, b keptJob) int { return cmp.Or(a.Ended.Compare(b.Ended), cmp.Compare(a.ID, b.ID)) })
	return jobs, nil
}

// RestoreFinished lists the jobs that ended before the box restarted, with their output unread. A host run that the engine
// still counts as running comes first, through RestoreHostJobs.
func (s *Server) RestoreFinished() error {
	kept, err := s.readKept()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var restored []*job
	for _, k := range kept {
		if _, ok := s.findLocked(k.ID); ok {
			continue
		}
		done := make(chan struct{})
		close(done)
		restored = append(restored, &job{id: k.ID, command: k.Command, description: k.Description, host: k.Host, timeout: k.Timeout, timedOut: k.TimedOut,
			started: k.Started, ended: k.Ended, exit: k.Exit, end: k.End, output: []byte(k.Output), now: s.cfg.now, owner: -1,
			proc: endedProcess{k.Exit}, done: done, noted: make(chan struct{}, 1), background: true, finished: true, stopped: k.End.Kind == contract.ShellJobStopped})
	}
	s.jobs = append(restored, s.jobs...)
	return nil
}

// keepEnded keeps j when it ended by itself or was stopped, not when the box is going: a host run goes on without the box.
func (s *Server) keepEnded(j *job) {
	select {
	case <-s.closed:
		return
	default:
	}
	if err := s.keep(j); err != nil {
		log.Printf("shell job %s: keep its output: %v", j.id, err)
	}
}
