package acp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/harness"
)

// Process owns one CLI and all of its stdio. Closing the transport is final:
// the process group must be gone before another process uses this state.
type Process struct {
	*Client
	Capabilities Capabilities
	Servers      []map[string]any

	cmd    *exec.Cmd
	stdin  io.Closer
	exited chan struct{}
	killed sync.Once
	stderr tail
}

// Keep only a bounded, masked diagnostic. Never echo raw CLI failures.
type tail struct {
	mu   sync.Mutex
	text string
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text += string(b)
	if len(t.text) > 2048 {
		t.text = t.text[len(t.text)-2048:]
	}
	return len(b), nil
}

func (p *Process) Stderr() string {
	p.stderr.mu.Lock()
	defer p.stderr.mu.Unlock()
	return harness.Mask(strings.ToValidUTF8(p.stderr.text, ""))
}

func start(command func(string) *exec.Cmd, handler Handler) (proc *Process, err error) {
	tmp, err := os.MkdirTemp("", "dyna-acp-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(tmp)
		}
	}()
	cmd := command(tmp)
	if cmd == nil || !filepath.IsAbs(cmd.Path) || !filepath.IsAbs(cmd.Dir) || cmd.Env == nil {
		return nil, errors.New("ACP requires an explicit binary, cwd and environment")
	}
	cmd.SysProcAttr = childAttrs()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	p := &Process{cmd: cmd, stdin: stdin, exited: make(chan struct{})}
	cmd.Stderr = &p.stderr
	cmd.WaitDelay = 2 * time.Second
	ready := make(chan error, 1)
	go func() {
		// Linux delivers Pdeathsig when the launching *thread* exits. Pin it
		// for the child's lifetime, not just for exec.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			ready <- fmt.Errorf("start ACP: %w", err)
			return
		}
		p.Client = NewClient(stdout, stdin, handler)
		ready <- nil
		<-p.Client.Done()
		p.stopGroup() // signal before Wait reaps the pid, never after reuse
		cmd.Wait()
		os.RemoveAll(tmp)
		close(p.exited)
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Process) stopGroup() {
	p.killed.Do(func() { syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL) })
}

// ErrStopUnconfirmed keeps a failed launch from looking like an ordinary
// setup refusal when we could not join the CLI.
var ErrStopUnconfirmed = errors.New("ACP process did not stop")

func (p *Process) Kill() error {
	p.stopGroup()
	select {
	case <-p.exited:
		return nil
	case <-time.After(2 * time.Second):
		return ErrStopUnconfirmed
	}
}

func (p *Process) Close() error {
	p.stdin.Close()
	select {
	case <-p.exited:
		return nil
	case <-time.After(2 * time.Second):
		return p.Kill()
	}
}
