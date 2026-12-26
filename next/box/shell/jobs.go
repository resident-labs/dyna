// Package shell runs the box's shell jobs and serves them to Dyna's Pi extension, whose bash and job tools they are.
package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
	"golang.org/x/sys/unix"
)

const (
	foregroundLimit = 30 * time.Second
	// outputWait bounds how long job output waits on a quiet running job, checking every outputPoll.
	outputWait         = 30 * time.Second
	outputPoll         = time.Second
	stopGrace          = 5 * time.Second
	outputLimit        = 1 << 20 // output kept per job; the buffer trims back to it at twice this size
	tailLimit          = 2000
	keepFinished       = 20
	retryStart         = time.Second
	retryMax           = 30 * time.Second
	statusLines        = 20   // output lines in a running job's status
	statusTail         = 4000 // bytes of output in a running job's status
	maxTimeout         = 7200 // seconds, as for a host run
	defaultHostTimeout = 600  // seconds, matching the engine's host run default
	// watchTick is how often a background job's processes are sampled, and idleAfter how long a job may go without output,
	// CPU use, reads or writes before its session is told.
	watchTick = time.Minute
	idleAfter = 5 * time.Minute
)

// nextMark is the running time at which a job reports next: 5, 15 and 30 minutes, then each hour.
func nextMark(ran time.Duration) time.Duration {
	for _, mark := range []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute} {
		if ran < mark {
			return mark
		}
	}
	return (ran/time.Hour + 1) * time.Hour
}

// process is one running command. Signal reaches its whole process group.
type process interface {
	Wait() (int, string)
	Signal(syscall.Signal)
	GroupAlive() bool // whether any process of the group is left, after the leader exited
	Group() int       // its process group in this box, or 0 when it runs elsewhere
}

type execProcess struct{ cmd *exec.Cmd }

func startBash(command, cwd, callID string, out io.Writer) (process, error) {
	return startBashEnv(command, cwd, callID, nil, out)
}

func startBashEnv(command, cwd, callID string, extraEnv []string, out io.Writer) (process, error) {
	// exec skips its own check of Dir when SysProcAttr is set, and leaves a bare "no such file". %q shows a zero-width character.
	if _, err := os.Stat(cwd); cwd != "" && err != nil {
		return nil, invalid(fmt.Sprintf("cwd %q does not exist", cwd))
	}
	cmd := exec.Command("bash", "-c", command)
	overrides := make(map[string]struct{}, len(extraEnv)+1)
	overrides[contract.ToolCallIDEnv] = struct{}{}
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrides[k] = struct{}{}
		}
	}
	base := os.Environ()
	env := make([]string, 0, len(base)+len(extraEnv)+1)
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		env = append(env, kv)
	}
	env = append(env, contract.ToolCallIDEnv+"="+callID)
	env = append(env, extraEnv...)
	cmd.Env = env
	cmd.Dir, cmd.Stdout, cmd.Stderr = cwd, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second // a background child that keeps the pipe open must not hold the job
	if err := StartLowPriority(cmd); err != nil {
		return nil, err
	}
	return &execProcess{cmd}, nil
}

func (p *execProcess) Wait() (int, string) {
	_ = p.cmd.Wait()
	status := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return -1, unix.SignalName(status.Signal())
	}
	return p.cmd.ProcessState.ExitCode(), ""
}

func (p *execProcess) GroupAlive() bool { return syscall.Kill(-p.cmd.Process.Pid, 0) == nil }

func (p *execProcess) Group() int { return p.cmd.Process.Pid }

func (p *execProcess) Signal(sig syscall.Signal) { _ = syscall.Kill(-p.cmd.Process.Pid, sig) }

// hostProcess is one command on a host. The engine runs it and answers when it ends. A signal asks the engine to stop it,
// and SIGKILL also stops waiting for the answer. A call that only ends stops nothing, since the box's connection to the
// engine can drop while the run is fine.
type hostProcess struct {
	done     chan struct{}
	cancel   context.CancelFunc // ends the call
	stop     func()             // asks the engine to stop the run
	stopOnce sync.Once
	stopped  chan struct{} // the explicit stop call returned, or none was needed
	code     int
	notified bool            // the engine already told the session about the result
	refused  *contract.Error // the engine ran nothing
	canceled bool            // the call ended without a result
}

func (p *hostProcess) Wait() (int, string) {
	<-p.done
	return p.code, ""
}

func (p *hostProcess) GroupAlive() bool { return false }

func (p *hostProcess) Group() int { return 0 }

func (p *hostProcess) Signal(sig syscall.Signal) {
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
			close(p.stopped)
		default:
			go func() {
				defer close(p.stopped)
				p.stop()
			}()
		}
	})
	if sig == syscall.SIGKILL {
		p.cancel()
	}
}

type job struct {
	id          contract.ShellJobID
	command     string
	description string
	host        contract.HostName
	timeout     int // seconds; 0 for no timeout
	started     time.Time
	now         func() time.Time
	proc        process
	done        chan struct{}
	noted       chan struct{} // a script told the agent something while its call still waited

	mu            sync.Mutex
	output        []byte // the newest output
	lastOutput    time.Time
	awake         time.Time // since when it has run without a pause: its start, or a script's last clock.sleep. Zero while a script sleeps
	base          int       // bytes dropped before output[0]
	read          int       // bytes already returned, counted from the start of all output
	owner         int
	ownerFinished bool
	exit          int
	end           *contract.ShellJobEnd
	finished      bool
	ended         time.Time
	background    bool
	waiting       int                 // job output calls waiting for the end
	answered      bool                // one of them got the end
	followers     []*job              // the scripts that asked for its output while it ran
	follows       *job                // the job a script asked for last
	asking        int                 // a script's job output calls running
	ends          []*job              // the followed jobs whose end a script has read
	told          []*job              // those of them that its answer names
	reporting     bool                // it has ended, and the engine has not heard so yet
	aside         *contract.Interrupt // the sender whose message ended the foreground wait
	stopped       bool
	timedOut      int            // the timeout in seconds, when it stopped the job
	notes         []string       // a script's notify texts not sent yet
	noting        bool           // sendNotes runs
	sending       sync.WaitGroup // sendNotes
	skipping      bool           // inside a line that was cut; drop it to its newline
}

func (j *job) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.writeLocked(p)
}

func (j *job) writeLocked(p []byte) (int, error) {
	n := len(p)
	j.lastOutput = j.now()
	if j.skipping {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			j.base += n
			return n, nil
		}
		j.base += i + 1
		p, j.skipping = p[i+1:], false
	}
	j.output = append(j.output, p...)
	if len(j.output) > 2*outputLimit {
		// Drop the oldest bytes through the next newline, so no token is left half-cut.
		// With no newline, drop everything and the rest of that line as well.
		cut := len(j.output) - outputLimit
		if i := bytes.IndexByte(j.output[cut:], '\n'); i >= 0 {
			cut += i + 1
		} else {
			cut, j.skipping = len(j.output), true
		}
		j.output = append(j.output[:0], j.output[cut:]...)
		j.base += cut
	}
	return n, nil
}

// unread returns the masked output not yet returned, and whether the job still runs.
func (j *job) unread() (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	start := max(j.read, j.base) - j.base
	end := len(j.output)
	if !j.finished {
		// A token may continue in the next write, so a running job releases whole lines only.
		end = start + bytes.LastIndexByte(j.output[start:], '\n') + 1
	}
	text := Mask(string(j.output[start:end]))
	if dropped := j.base - j.read; dropped > 0 {
		text = fmt.Sprintf("[%d bytes of earlier output were dropped]\n%s", dropped, text)
	}
	j.read = j.base + end
	return text, !j.finished
}

// running reports the job at now, or false once it has ended or been stopped.
func (j *job) running(now time.Time) (contract.ShellJobRunningRequest, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finished || j.stopped {
		return contract.ShellJobRunningRequest{}, false
	}
	req := contract.ShellJobRunningRequest{Job: j.id, Description: j.description, RanMinutes: int(now.Sub(j.started) / time.Minute)}
	if !j.lastOutput.IsZero() {
		quiet := int(now.Sub(j.lastOutput) / time.Minute)
		req.QuietMinutes = &quiet
		// A token may continue in the next write, so a running job releases whole lines only.
		lines := strings.Split(strings.TrimRight(Mask(string(j.output[:bytes.LastIndexByte(j.output, '\n')+1])), "\n"), "\n")
		text := strings.Join(lines[max(0, len(lines)-statusLines):], "\n")
		req.Tail = strings.ToValidUTF8(text[max(0, len(text)-statusTail):], "")
	}
	return req, true
}

func (j *job) status() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.finished {
		return "running"
	}
	switch j.end.Kind {
	case contract.ShellJobStopped:
		if j.timedOut > 0 {
			return timeoutNote(j.timedOut)
		}
		return "stopped"
	case contract.ShellJobSignaled:
		return "signal " + j.end.Signal
	default:
		return fmt.Sprintf("exit %d", j.exit)
	}
}

func (j *job) elapsedSeconds() int {
	if j.started.IsZero() {
		return 0
	}
	j.mu.Lock()
	finished, ended := j.finished, j.ended
	j.mu.Unlock()
	if finished && !ended.IsZero() {
		return max(0, int(ended.Sub(j.started)/time.Second))
	}
	if j.now == nil {
		return 0
	}
	return max(0, int(j.now().Sub(j.started)/time.Second))
}

// Run is one bash call.
type Run struct {
	Command     string              `json:"command"`
	Description string              `json:"description"`
	Cwd         string              `json:"cwd"` // absolute in the box; on a host, from its login folder
	CallID      string              `json:"callId"`
	Host        contract.HostName   `json:"host"`    // empty: this box
	Timeout     int                 `json:"timeout"` // seconds; 0: none in the box, the engine's default on a host
	Job         contract.ShellJobID `json:"-"`       // the job server owns the handle, including on reattach
	ClientID    string              `json:"-"`       // set by the job server for a host run, which HostStop names
	Env         []string            `json:"-"`       // extra environment variables injected by compute (never model input)
	OnExit      func()              `json:"-"`       // called once when the process finishes or fails to start
	Script      Script              `json:"-"`       // runs in place of Command, which is then the script's code
	Kill        bool                `json:"-"`       // RunToEnd's ctx kills it at once, with no grace period
}

func timeoutNote(seconds int) string { return fmt.Sprintf("stopped after its %d s timeout", seconds) }

// Config sets what the tests replace.
type Config struct {
	After  func(time.Duration) <-chan time.Time      // the clock
	Report func(contract.ShellJobEndedRequest) error // called when a background job ends; retried until it succeeds
	// Running is called at each mark of a background job's running time, and once when it goes idle. A failed call is not
	// retried: the next one says more.
	Running func(contract.ShellJobRunningRequest) error
	// Host runs a command through the engine or rejoins it by client ID. All output comes as the run ends.
	// Ending the context ends only the call. Notified means the engine already sent the end notice.
	Host func(context.Context, Run, io.Writer) (code int, notified bool, problem *contract.Error)
	// HostStop asks the engine to stop the run that Host started with that client ID.
	HostStop func(ctx context.Context, clientID string) error
	// Keep is the folder for finished background jobs, which a restarted box lists again. Without it none are kept.
	Keep string

	newID       func() contract.ShellJobID
	start       func(command, cwd, callID string, out io.Writer) (process, error)
	customStart bool
	now         func() time.Time             // the clock for a job's start and end
	sample      func(int) map[int]procSample // the processes of a group, by pid
}

// Server owns the box's jobs. They outlive any Pi process.
type Server struct {
	cfg      Config
	closed   chan struct{}
	aside    *interruption // closes on a message; StepAside replaces it for later commands
	mu       sync.Mutex
	jobs     []*job
	viewNext int
	keeping  sync.Mutex // one write to Keep at a time
}

func New(cfg Config) *Server {
	if cfg.newID == nil {
		cfg.newID = func() contract.ShellJobID {
			var b [6]byte
			_, _ = rand.Read(b[:])
			return contract.ShellJobID("job_" + hex.EncodeToString(b[:]))
		}
	}
	if cfg.start == nil {
		cfg.start = startBash
	} else {
		cfg.customStart = true
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.sample == nil {
		cfg.sample = readGroup
	}
	return &Server{cfg: cfg, closed: make(chan struct{}), aside: &interruption{done: make(chan struct{})}}
}

type interruption struct {
	done   chan struct{}
	sender contract.Interrupt
}

// StepAside ends every foreground wait, so Pi reads the queued message.
// A job already in the background is unaffected.
func (s *Server) StepAside(sender contract.Interrupt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aside.sender = sender
	close(s.aside.done)
	s.aside = &interruption{done: make(chan struct{})}
}

func (s *Server) find(id contract.ShellJobID) (*job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findLocked(id)
}

func (s *Server) findLocked(id contract.ShellJobID) (*job, bool) {
	for _, j := range s.jobs {
		if j.id == id {
			return j, true
		}
	}
	return nil, false
}

func hostDescription(description string) string {
	text := Mask(description)
	return strings.ToValidUTF8(text[:min(len(text), contract.HostJobDescriptionLimit)], "")
}

// startHost hands a command to the engine. A refusal also goes in the output, in case the call has moved to the background.
func (s *Server) startHost(r Run, out io.Writer) *hostProcess {
	if r.ClientID == "" {
		var id [16]byte
		_, _ = rand.Read(id[:])
		r.ClientID = hex.EncodeToString(id[:])
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &hostProcess{done: make(chan struct{}), cancel: cancel, stopped: make(chan struct{})}
	p.stop = func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), stopGrace)
		defer cancel()
		if err := s.cfg.HostStop(stopCtx, r.ClientID); err != nil {
			log.Printf("host run %s: stop: %v", r.ClientID, err)
		}
	}
	go func() {
		defer close(p.done)
		defer cancel()
		p.code, p.notified, p.refused = s.cfg.Host(ctx, r, out)
		if p.refused != nil && ctx.Err() != nil {
			// The box stopped waiting; the engine refused nothing.
			p.code, p.refused, p.canceled = -1, nil, true
			return
		}
		if p.refused != nil {
			p.code = 1
			_, _ = fmt.Fprintln(out, refusal{*p.refused})
		}
	}()
	return p
}

func (s *Server) newJob(r Run, started time.Time) *job {
	timeout := r.Timeout
	if r.Host != "" && timeout == 0 {
		timeout = defaultHostTimeout
	}
	return &job{id: r.Job, command: r.Command, description: r.Description, host: r.Host, timeout: timeout,
		started: started, awake: started, now: s.cfg.now, owner: -1, done: make(chan struct{}), noted: make(chan struct{}, 1)}
}

// RestoreHostJobs rejoins the engine's host runs in the background before the workspace accepts tool calls.
func (s *Server) RestoreHostJobs(jobs []contract.BoxHostJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range jobs {
		if _, ok := s.findLocked(h.Job); ok {
			continue
		}
		r := Run{Job: h.Job, ClientID: h.ClientID, Host: h.Host, Command: h.Command, Description: hostDescription(h.Description), Cwd: h.Cwd, Timeout: h.Timeout}
		j := s.newJob(r, h.Started)
		j.background = true
		j.proc = s.startHost(r, j)
		s.jobs = append(s.jobs, j)
		go s.wait(j, nil)
		if s.cfg.Running != nil {
			go s.watch(j)
		}
	}
}

// run starts a command and waits up to the foreground limit, or until a message arrives. A job still running then continues
// in the background.
func (s *Server) run(cancel <-chan struct{}, r Run) (*job, error) {
	s.mu.Lock()
	aside := s.aside
	s.mu.Unlock()
	j, err := s.begin(r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.jobs = append(s.dropOldFinished(), j)
	s.mu.Unlock()
	s.follow(j, r)
	stepped := false
	limit := s.cfg.After(foregroundLimit)
	var longest <-chan time.Time
	var ended <-chan struct{} // the job a script waits for
	again := false            // a second look at whether it waits
wait:
	for {
		select {
		case <-j.done:
			if host, ok := j.proc.(*hostProcess); ok && host.refused != nil {
				s.forget(j)
				return nil, refusal{*host.refused}
			}
			return j, nil
		case <-limit:
			other, waits := j.waitsFor()
			if other == nil {
				select {
				case <-ended: // at this very moment
					limit, ended = s.cfg.After(foregroundLimit), nil
					continue
				default:
					break wait
				}
			}
			if !waits {
				if again {
					break wait
				}
				// It may be between two reads, as a read lasts as long as this limit.
				again, limit = true, s.cfg.After(outputPoll)
				continue
			}
			again = false
			if longest == nil {
				longest = s.cfg.After(followLimit - foregroundLimit)
			}
			limit, ended = s.cfg.After(foregroundLimit), other.done
		case <-ended:
			// The script gets as long again for what it does with the result.
			limit, ended = s.cfg.After(foregroundLimit), nil
		case <-longest:
			break wait
		case <-aside.done:
			stepped = true
			break wait
		case <-j.noted:
			break wait
		case <-cancel:
			break wait
		}
	}
	j.mu.Lock()
	j.background = !j.finished
	if stepped && j.background {
		sender := aside.sender
		j.aside = &sender
	}
	watch := j.background && s.cfg.Running != nil
	j.mu.Unlock()
	if watch {
		go s.watch(j)
	}
	return j, nil
}

// RunToEnd runs a command for a script and returns when it ends. It is no job of its own: ending ctx stops it.
func (s *Server) RunToEnd(ctx context.Context, r Run) (Result, error) {
	if err := check(r); err != nil {
		return Result{}, err
	}
	j, err := s.begin(r)
	if err != nil {
		return Result{}, err
	}
	s.follow(j, r)
	select {
	case <-j.done:
	case <-ctx.Done():
		if r.Kill {
			j.proc.Signal(syscall.SIGKILL)
			<-j.done
		} else {
			s.stop(j)
		}
		return Result{}, ctx.Err()
	}
	if host, ok := j.proc.(*hostProcess); ok && host.refused != nil {
		return Result{}, refusal{*host.refused}
	}
	return result(j), nil
}

// begin starts a command or a script.
func (s *Server) begin(r Run) (*job, error) {
	r.Job = s.cfg.newID()
	if r.Host != "" {
		r.Description = hostDescription(r.Description)
	} else {
		r.Description = Mask(r.Description)
	}
	j := s.newJob(r, s.cfg.now())
	switch {
	case r.Script != nil:
		j.proc = startScript(func(ctx context.Context, out io.Writer) int {
			defer j.tellEnds()
			return r.Script(ctx, out)
		}, j)
	case r.Host != "":
		j.proc = s.startHost(r, j)
	default:
		var err error
		if len(r.Env) > 0 && s.cfg.customStart == false {
			j.proc, err = startBashEnv(r.Command, r.Cwd, r.CallID, r.Env, j)
		} else {
			j.proc, err = s.cfg.start(r.Command, r.Cwd, r.CallID, j)
		}
		if err != nil {
			if r.OnExit != nil {
				r.OnExit()
			}
			return nil, err
		}
	}
	return j, nil
}

// follow records a started job's end, and stops it at its timeout.
func (s *Server) follow(j *job, r Run) {
	go s.wait(j, r.OnExit)
	if r.Host == "" && r.Timeout > 0 {
		go s.expire(j, r.Timeout) // the engine ends a host run at its timeout
	}
}

func (s *Server) wait(j *job, onExit func()) {
	code, signal := j.proc.Wait()
	if onExit != nil {
		onExit()
	}
	j.mu.Lock()
	j.exit, j.finished, j.ended = code, true, s.cfg.now()
	j.end = &contract.ShellJobEnd{Kind: contract.ShellJobExited, Code: code}
	if signal != "" {
		j.end = &contract.ShellJobEnd{Kind: contract.ShellJobSignaled, Signal: signal}
	}
	if j.stopped {
		j.end = &contract.ShellJobEnd{Kind: contract.ShellJobStopped}
	}
	report := j.background
	j.reporting = report
	j.answered = j.waiting > 0
	j.mu.Unlock()
	close(j.done)
	j.sending.Wait()
	if report {
		if s.cfg.Keep != "" {
			s.keepEnded(j) // before the engine hears of the end, which lets a box update start
		}
		s.report(j)
		j.mu.Lock()
		j.reporting = false
		j.mu.Unlock()
	}
}

// expire stops a job at its timeout, in the foreground or the background, as job stop would.
func (s *Server) expire(j *job, seconds int) {
	select {
	case <-s.cfg.After(time.Duration(seconds) * time.Second):
	case <-j.done:
		return
	case <-s.closed:
		return
	}
	j.mu.Lock()
	expired := !j.finished && !j.stopped
	if expired {
		j.stopped, j.timedOut = true, seconds
	}
	j.mu.Unlock()
	if expired {
		s.stop(j)
	}
}

// forget drops a job that never ran.
func (s *Server) forget(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = slices.DeleteFunc(s.jobs, func(other *job) bool { return other == j })
}

// watch samples a background job's processes each tick until it ends or is stopped. It reports the job at each mark of its
// running time, and once when the job has had no output and its processes no CPU use, reads or writes for idleAfter; after
// that, only activity followed by another idle stretch reports again. A job on a host has no processes here and is never
// idle. A script's time counts from its last clock.sleep, and it is not reported while it sleeps.
func (s *Server) watch(j *job) {
	group := j.proc.Group()
	var procs map[int]procSample
	active, idleSent := j.started, false
	since := j.started
	mark := nextMark(s.cfg.now().Sub(since))
	for {
		select {
		case <-s.cfg.After(watchTick):
		case <-j.done:
			return
		case <-s.closed:
			return
		}
		now := s.cfg.now()
		var list string
		if group > 0 {
			cur := s.cfg.sample(group)
			var busy bool
			if list, busy = compareGroup(procs, cur); busy {
				active, idleSent = now, false
			}
			procs = cur
		}
		j.mu.Lock()
		if j.lastOutput.After(active) {
			active, idleSent = j.lastOutput, false
		}
		awake := j.awake
		j.mu.Unlock()
		if awake.IsZero() {
			continue
		}
		if !awake.Equal(since) {
			since, mark = awake, nextMark(0)
		}
		ran := now.Sub(since)
		idle := group > 0 && !idleSent && now.Sub(active) >= idleAfter
		if !idle && ran < mark {
			continue
		}
		req, running := j.running(now)
		if !running {
			return
		}
		req.Processes = Mask(list)
		if idle {
			minutes := int(now.Sub(active) / time.Minute)
			req.IdleMinutes, idleSent = &minutes, true
		}
		if ran >= mark {
			mark = nextMark(ran)
		}
		if err := s.cfg.Running(req); err != nil {
			log.Printf("shell job %s: status: %v", j.id, err)
		}
	}
}

// dropOldFinished keeps the running jobs and the last few finished ones.
func (s *Server) dropOldFinished() []*job {
	kept := make([]*job, 0, len(s.jobs))
	finished := 0
	for i := len(s.jobs) - 1; i >= 0; i-- {
		j := s.jobs[i]
		select {
		case <-j.done:
			if finished++; finished > keepFinished {
				continue
			}
		default:
		}
		kept = append(kept, j)
	}
	slices.Reverse(kept)
	return kept
}

func (s *Server) report(j *job) {
	host, _ := j.proc.(*hostProcess)
	if host != nil && host.canceled {
		select {
		case <-s.closed:
			return // The engine reports a detached host run's result.
		default:
		}
	}
	told := s.told(j)
	j.mu.Lock()
	text := Mask(string(j.output)) // mask first: cutting first could split a token
	tail := strings.ToValidUTF8(text[max(0, len(text)-tailLimit):], "")
	if j.timedOut > 0 {
		if tail != "" && !strings.HasSuffix(tail, "\n") {
			tail += "\n"
		}
		tail += "[" + timeoutNote(j.timedOut) + "]"
	}
	// Clear the job without a second wake if the agent stopped it, job output or a script returned its end, or the engine already sent the result.
	silent := j.stopped && j.timedOut == 0 || j.answered || told || host != nil && host.notified
	req := contract.ShellJobEndedRequest{Job: j.id, Description: j.description, End: j.end, ExitCode: j.exit, Tail: tail, Silent: silent}
	j.mu.Unlock()
	for delay := retryStart; s.cfg.Report(req) != nil; delay = min(delay*2, retryMax) {
		select {
		case <-s.cfg.After(delay):
		case <-s.closed:
			return
		}
	}
}

// stop ends the job's process group: SIGTERM, then SIGKILL after the grace period.
func (s *Server) stop(j *job) {
	j.mu.Lock()
	if !j.finished {
		j.stopped = true
	}
	j.mu.Unlock()
	grace := s.cfg.After(stopGrace)
	j.proc.Signal(syscall.SIGTERM)
	select {
	case <-j.done:
		if !j.proc.GroupAlive() {
			return
		}
		<-grace // the leader exited but a child ignores SIGTERM
	case <-grace:
	}
	j.proc.Signal(syscall.SIGKILL)
	<-j.done
}

// Running names the jobs that the engine still counts and which of them run on a host: a job that ended is one until its end is
// reported. Without it the turn's end would not count the job, and the report would then take another one off the count.
func (s *Server) Running() (jobs, hosts []contract.ShellJobID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		j.mu.Lock()
		counts := !j.finished || j.reporting
		j.mu.Unlock()
		if counts {
			jobs = append(jobs, j.id)
			if j.host != "" {
				hosts = append(hosts, j.id)
			}
		}
	}
	slices.Sort(jobs)
	slices.Sort(hosts)
	return jobs, hosts
}

// Close kills box-local job groups and detaches host runs. It waits up to the stop grace period for explicit host stops
// already requested, without requesting new ones.
func (s *Server) Close() {
	close(s.closed)
	s.mu.Lock()
	var stops []chan struct{}
	for _, j := range s.jobs {
		if host, ok := j.proc.(*hostProcess); ok {
			// If no explicit stop won stopOnce, there is nothing to wait for.
			host.stopOnce.Do(func() { close(host.stopped) })
			host.cancel()
			stops = append(stops, host.stopped)
		} else {
			j.proc.Signal(syscall.SIGKILL)
		}
	}
	s.mu.Unlock()
	for _, stopped := range stops {
		<-stopped
	}
}

// View returns a fresh or incremental masked owner view without moving agent reads.
func (s *Server) View(reset bool) []contract.ShellJobOutput {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []contract.ShellJobOutput
	budget := 256 << 10
	first := s.viewNext
	for i := range s.jobs {
		index := (first + i) % len(s.jobs)
		j := s.jobs[index]
		j.mu.Lock()
		if reset {
			j.owner = -1
		}
		if budget <= 0 {
			j.mu.Unlock()
			continue
		}
		start := max(j.owner, j.base) - j.base
		end := len(j.output)
		if !j.finished {
			end = bytes.LastIndexByte(j.output, '\n') + 1
		}
		fresh := j.owner < j.base || end-start > 64<<10
		if fresh {
			start = max(0, end-(64<<10))
			if start > 0 {
				if i := bytes.IndexByte(j.output[start:end], '\n'); i >= 0 {
					start += i + 1
				} else {
					start = end
				}
			}
		}
		if end < start {
			end = start
		}
		if fresh || end > start || j.ownerFinished != j.finished {
			command := Mask(j.command)
			command = strings.ToValidUTF8(command[:min(len(command), 4<<10)], "")
			result = append(result, contract.ShellJobOutput{Job: j.id, Description: j.description, Host: j.host, End: j.end, Command: command, Running: !j.finished, ExitCode: j.exit, Text: Mask(string(j.output[start:end])), Reset: fresh,
				Started: j.started, Ended: j.ended})
			budget -= end - start + len(command) + 256 // JSON fields and job ID
			s.viewNext = (index + 1) % len(s.jobs)
		}
		j.owner, j.ownerFinished = j.base+end, j.finished
		j.mu.Unlock()
	}
	return result
}
