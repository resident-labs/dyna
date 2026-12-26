package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/codemode"
	"github.com/resident-labs/dyna/box/shell"
)

// The workflow script loader: a script in the Claude Code dialect, `export const meta = {…}` then a body with
// top-level await and return, run in a QuickJS VM of its own on PiG's codemode sandbox, with an API a prelude builds inside the VM.

// metaDeclaration is the start of a script's `export const meta`, which the engine reads and the script only needs as a value.
var metaDeclaration = regexp.MustCompile(`^((?:\s|//[^\n]*\n|/\*[\s\S]*?\*/)*)export\s+const\s+meta\b`)

var parseLocation = regexp.MustCompile(`\bat codemode\.js:(\d+):`)

type scriptFailure struct {
	Reason  string `json:"reason"`
	Report  string `json:"report"`
	Step    string `json:"step"`
	RawText string `json:"rawText,omitempty"`
	Line    int    `json:"-"` // where parsing stopped, 0 when unknown
}

func strictOpts(raw json.RawMessage, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// runScriptVM runs source as the body of an async function whose parameter destructures api, with its own block inside, so its
// declarations may reuse those names; it starts on the first line, so the line numbers of its errors are its own. prelude is a
// JavaScript function expression, called with preludeArgs (JavaScript expressions), that returns a function which takes the
// script and returns its outcome, as the value. A script that does not parse comes back as a failure; err is for a VM that could
// not finish: ctx ended, or the sandbox failed.
func runScriptVM(ctx context.Context, source, api, prelude string, preludeArgs []string, memory uint32, globals []codemode.Tool) (json.RawMessage, *scriptFailure, error) {
	// A script waits hours for its agents, so the VM has no deadline: each call has its own timeout, and ctx stops it.
	sandbox, err := codemode.NewSandbox(codemode.SandboxOptions{TimeoutMs: math.Inf(1), MemoryLimitBytes: memory, Globals: globals})
	if err != nil {
		return nil, nil, err
	}
	defer sandbox.Close()
	code := "async function script({" + api + "}) {{" + metaDeclaration.ReplaceAllString(source, "${1}const meta") + "\n}}\n" +
		"return await (" + prelude + ")(" + strings.Join(preludeArgs, ", ") + ")(script)"
	result, err := sandbox.Execute(ctx, code, codemode.ExecuteOptions{})
	if err != nil {
		return nil, nil, err
	}
	if !result.OK {
		if result.Error.Kind != codemode.ErrorScript {
			return nil, nil, errors.New(result.Error.Message)
		}
		// The script did not parse, so it never ran.
		report := result.Error.Name + ": " + result.Error.Message
		var line int
		if at := parseLocation.FindStringSubmatch(result.Error.Stack); at != nil {
			line, _ = strconv.Atoi(at[1])
			// Unclosed expressions can point into the generated wrapper instead.
			if line > strings.Count(source, "\n")+1 {
				report += " (at end of script)"
			} else {
				report += " (line " + at[1] + ")"
			}
		}
		return nil, &scriptFailure{Reason: result.Error.Message, Report: report, Line: line}, nil
	}
	return result.Value, nil, nil
}

const commandOutputBytes = 64 << 10 // how much of each output stream exec() returns

type commandOpts struct {
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	Timeout int               `json:"timeout"` // seconds
	Check   *bool             `json:"check"`
	Label   string            `json:"label"`
	Phase   string            `json:"phase"`
}

type commandResult struct {
	Code       int    `json:"code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"durationMs"`
}

// runCommand runs argv with no model, in dir or opts.Cwd under it, for at most limit, and returns what it did; a nonempty
// reason means it failed. The caller holds the build lock, so a build in the command does not queue for it.
func runCommand(ctx context.Context, dir string, argv []string, opts commandOpts, limit time.Duration) (commandResult, string) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	if opts.Cwd != "" {
		cmd.Dir = filepath.Join(dir, opts.Cwd)
		if filepath.IsAbs(opts.Cwd) {
			cmd.Dir = opts.Cwd
		}
	}
	cmd.Env = append(os.Environ(), "DYNA_BUILD_LOCK=held")
	for name, value := range opts.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr tail
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	started := time.Now()
	// Low priority, like a command of the shell tool: the box agent keeps its CPU while a build uses the cap.
	err := shell.StartLowPriority(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	result := commandResult{Code: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String(), DurationMS: time.Since(started).Milliseconds()}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return result, fmt.Sprintf("timed out after %s", limit)
	}
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		return result, err.Error()
	case err != nil && (opts.Check == nil || *opts.Check):
		return result, fmt.Sprintf("exit code %d: %s", result.Code, strings.TrimSpace(result.Stderr))
	}
	return result, ""
}

// finalText is a run's result as a reply reads: a string as it is, anything else as JSON, and no result as nothing.
func finalText(value json.RawMessage) string {
	var text string
	if json.Unmarshal(value, &text) == nil {
		return text
	}
	return string(value)
}

// tail keeps the last bytes of a stream.
type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if extra := len(t.data) - commandOutputBytes; extra > 0 {
		t.data = t.data[extra:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.data), "")
}
