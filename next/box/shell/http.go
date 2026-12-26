package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// Result is what a call says about one job. Its field names are what codemode scripts read.
type Result struct {
	Repeated bool                `json:"-"` // the turn's reader already answered running for this job
	Waits    bool                `json:"-"` // read by a workflow worker, which nothing wakes: its job output waits for the end
	Output   string              `json:"output"`
	Job      contract.ShellJobID `json:"job"`
	Running  bool                `json:"running"`
	Status   string              `json:"status"`
	ExitCode *int                `json:"exit_code,omitempty"`
	// Interrupt names the engine-checked sender that ended the foreground wait.
	Interrupt      *contract.Interrupt `json:"interrupt,omitempty"`
	MessageArrived bool                `json:"message_arrived,omitempty"`
	// WakeSkipped marks a job output answer that carries an end reported as silent: the engine wakes the session if it drops it.
	WakeSkipped    bool `json:"wake_skipped,omitempty"`
	ElapsedSeconds int  `json:"elapsed_seconds,omitempty"`
	TimeoutSeconds int  `json:"timeout_seconds,omitempty"`
}

// Listed is one row of the job list.
type Listed struct {
	Job            contract.ShellJobID `json:"job"`
	Status         string              `json:"status"`
	Command        string              `json:"command"`
	Description    string              `json:"description,omitempty"`
	Host           contract.HostName   `json:"host,omitempty"`
	ElapsedSeconds int                 `json:"elapsed_seconds,omitempty"`
	TimeoutSeconds int                 `json:"timeout_seconds,omitempty"`
}

// Jobs is the job list.
type Jobs struct {
	Jobs []Listed `json:"jobs"`
}

// JobCall is one call of the job tool.
type JobCall struct {
	Action string              `json:"action"`
	Job    contract.ShellJobID `json:"job"`
}

// refusal is a call turned down with a typed error, here or by the engine.
type refusal struct{ problem contract.Error }

func (r refusal) Error() string { return string(r.problem.Code) + ": " + r.problem.Message }

func invalid(message string) refusal {
	return refusal{contract.Error{Code: contract.ErrInvalid, Message: message}}
}

// Run is the bash tool: it starts a command and returns when it ends, at the foreground limit, when a message arrives or
// when ctx ends. A command still running then goes on as a background job.
func (s *Server) Run(ctx context.Context, run Run) (_ Result, err error) {
	if run.OnExit != nil {
		cleanup := sync.OnceFunc(run.OnExit)
		run.OnExit = cleanup
		defer func() {
			if err != nil {
				cleanup()
			}
		}()
	}
	if err := check(run); err != nil {
		return Result{}, err
	}
	if run.Script == nil && waitOnly(run.Command) {
		return Result{}, invalid("sleep only waits. Dyna wakes you when a child reports, a job ends or CI finishes.")
	}
	j, err := s.run(ctx.Done(), run)
	if err != nil {
		return Result{}, err
	}
	answer := result(j)
	answer.MessageArrived = answer.Running && j.aside != nil
	answer.Interrupt = j.aside
	return answer, nil
}

func check(run Run) error {
	if strings.TrimSpace(run.Command) == "" {
		return invalid("command is required (fields: command, cwd, host, description, timeout)")
	}
	if run.Script == nil && strings.ContainsRune(run.Command, 0) {
		return invalid("the command contains a NUL byte, which bash can't take. Write it as an escape that the program reads, such as printf '\\0'")
	}
	if run.Timeout < 0 || run.Timeout > maxTimeout {
		return invalid(fmt.Sprintf("timeout is in seconds, at most %d", maxTimeout))
	}
	return nil
}

// Handler serves the extension over plain JSON. A refused call answers with its typed error.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /run", serve(func(r *http.Request, run Run) (any, error) {
		return s.Run(r.Context(), run)
	}))
	mux.HandleFunc("POST /job", serve(func(r *http.Request, call JobCall) (any, error) {
		return s.Job(r.Context(), call)
	}))
	return mux
}

func serve[T any](handle func(*http.Request, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request T
		var answer any
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request)
		if err != nil {
			err = invalid(err.Error())
		} else {
			answer, err = handle(r, request)
		}
		w.Header().Set("Content-Type", "application/json")
		var refused refusal
		switch {
		case errors.As(err, &refused):
			w.WriteHeader(http.StatusBadRequest)
			answer = refused.problem
		case err != nil:
			w.WriteHeader(http.StatusInternalServerError)
			answer = contract.Error{Code: contract.ErrUnavailable, Message: err.Error()}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// Job is the job tool. A list answers with Jobs, the other actions with a Result.
func (s *Server) Job(ctx context.Context, call JobCall) (any, error) {
	if call.Action == "list" {
		s.mu.Lock()
		defer s.mu.Unlock()
		jobs := Jobs{Jobs: []Listed{}}
		for _, j := range s.jobs {
			jobs.Jobs = append(jobs.Jobs, Listed{Job: j.id, Status: j.status(), Command: Mask(j.command), Description: j.description, Host: j.host, ElapsedSeconds: j.elapsedSeconds(), TimeoutSeconds: j.timeout})
		}
		return jobs, nil
	}
	if call.Action != "output" && call.Action != "stop" {
		return nil, invalid("action is output, stop or list (fields: action, job)")
	}
	j, ok := s.find(call.Job)
	if !ok {
		return nil, unknownJob(call.Job)
	}
	if call.Action == "stop" {
		s.stop(j)
		return result(j), nil
	}
	return s.awaitOutput(ctx, j, true), nil
}

// AwaitEnd is a workflow worker's job output. Nothing wakes a worker, so it waits until the job ends or the call is cancelled.
func (s *Server) AwaitEnd(ctx context.Context, id contract.ShellJobID) (Result, error) {
	j, ok := s.find(id)
	if !ok {
		return Result{}, unknownJob(id)
	}
	select {
	case <-j.done:
	case <-ctx.Done():
	}
	out := result(j)
	out.Waits = true
	return out, nil
}

// awaitOutput returns a running job's output after waiting up to outputWait, gathering every line printed meanwhile. It
// returns early only when the job ends or a message arrives for the session, so reading a job in a loop costs one model call
// per wait, however much the job prints. A job that ends meanwhile is answered here and sends no notice, unless ctx ended
// first, since nobody reads the answer then. claims is false for a script, whose own end decides about the notice.
func (s *Server) awaitOutput(ctx context.Context, j *job, claims bool) Result {
	if claims {
		j.mu.Lock()
		j.waiting++
		j.mu.Unlock()
	}
	waiting := claims
	// leave ends the claim on the job's notice and says whether the job ended before that.
	leave := func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		if waiting {
			j.waiting--
			waiting = false
		}
		return j.finished
	}
	defer leave()
	s.mu.Lock()
	aside := s.aside
	s.mu.Unlock()
	limit := s.cfg.After(outputWait)
	var text strings.Builder
	for {
		out := result(j)
		text.WriteString(out.Output)
		out.Output = text.String()
		if !out.Running {
			j.mu.Lock()
			out.WakeSkipped = j.answered
			j.mu.Unlock()
			return out
		}
		select {
		case <-j.done:
		case <-ctx.Done():
			return out
		case <-aside.done:
			if leave() {
				continue
			}
			out.MessageArrived = true
			sender := aside.sender
			out.Interrupt = &sender
			return out
		case <-limit:
			if leave() {
				continue
			}
			return out
		case <-s.cfg.After(outputPoll):
		}
	}
}

var jobID = regexp.MustCompile(`^job_[0-9a-f]{12}$`)

// unknownJob says why a job is not here.
func unknownJob(id contract.ShellJobID) error {
	switch {
	case id == "":
		return invalid("job is required for output and stop (fields: action, job)")
	case !jobID.MatchString(string(id)):
		return invalid(fmt.Sprintf("no job %q: a job ID looks like job_1f3a9c0b7d42, and job list shows the current ones", id))
	}
	return refusal{contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no job %s in this box. Use job list to see running jobs and the last %d finished ones. A box restart ends local jobs. Running host jobs keep their IDs through a box refresh or harness switch. Check the end notice for a finished job.", id, keepFinished)}}
}

// result returns the unread output and the job state.
func result(j *job) Result {
	text, running := j.unread()
	out := Result{Output: text, Job: j.id, Running: running, Status: "running", ElapsedSeconds: j.elapsedSeconds(), TimeoutSeconds: j.timeout}
	if !running {
		out.Status = j.status()
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.end.Kind == contract.ShellJobExited {
			out.ExitCode = &j.exit
		}
		out.WakeSkipped = len(j.told) > 0
	}
	return out
}
