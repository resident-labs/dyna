package shell

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/extensions/sdk"
)

const (
	// OutputLimit is what the model reads of a long output; the whole output goes to a file.
	OutputLimit = 12 << 10
	titleLimit  = 100 // characters of a job's title in the list
	MovedNote   = "The job is in the background; Dyna will wake you when it completes."
	// WorkerMovedNote is MovedNote for a workflow worker, which nothing wakes.
	WorkerMovedNote = "The job is in the background; job output waits for it to end."
	SteppedNote     = " sent you a message, so this command moved to the background, where it keeps running. job output reads its new output, and Dyna will wake you when it completes."
	// AbortedNote is bash's answer when the turn was stopped during the call. The job server keeps a command that had
	// started, in the background, whether it runs in the box or on a host.
	AbortedNote = "The turn was stopped while this call ran, so its answer was dropped. A command that had started keeps running in the background; job list shows it, and Dyna will wake you when it completes."

	// BashDescription and BashParameters define the bash tool shared by PiG (dynaext) and agy (sandboxmcp).
	BashDescription = "Runs a command with bash in your box, or on another machine with host.\n- After 30 seconds, or when the user writes to you, the command keeps running as a job and you get the result when it ends. Don't detach it yourself, and don't wait with sleep.\n- Shows the last 12 KB of output and names a file that has all of it.\n- To read and change files, use read and edit.\n- Pass longer text with a quoted heredoc (`<<'E'`), so bash leaves it as it is.\n- You have no sudo. If something is missing, see the skill `dyna-images`.\n- `/tmp` is memory and empties when the box stops.\n- After a failed commit hook, fix the problem and commit again. Skip hooks or signing only if the user agrees."
	BashParameters  = `{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string","description":"What the command is for, as its title in the Jobs list"},"cwd":{"type":"string"},"host":{"type":"string"},"timeout":{"type":"integer","description":"Seconds, not milliseconds, before the command is stopped, at most 7200. A host run stops at 600 by default; a box run has no timeout unless set"}},"required":["command"]}`

	// JobDescription and JobParameters define the job tool shared by PiG (dynaext) and agy (sandboxmcp).
	JobDescription = "Shows or stops commands that run in the background.\n- output gives the new text since you last looked, list shows all jobs, stop ends one.\n- You're woken when a job ends, so look earlier only if you need something from it now."
	// WorkerJobDescription is the job tool of a workflow worker, which nothing wakes.
	WorkerJobDescription = "output: new text since the last read (up to 12 KiB; full output saved to a file). Waits until the job ends.\nstop: stop the job's process group."
	JobParameters        = `{"type":"object","properties":{"action":{"type":"string","enum":["output","stop","list"]},"job":{"type":"string"}},"required":["action"]}`
)

func jobTiming(elapsed, timeout int) string {
	if elapsed <= 0 && timeout <= 0 {
		return ""
	}
	e := (time.Duration(max(0, elapsed)) * time.Second).String()
	if timeout > 0 {
		return e + " / " + (time.Duration(timeout) * time.Second).String()
	}
	return e
}

// FormatResult formats one job's state for the model and returns both the display text and the structured JSON.
// A nonzero exit is not a tool error, since grep finding nothing is one: the text says the code.
func FormatResult(answer Result, moved bool) (string, json.RawMessage, error) {
	state := fmt.Sprintf("[job %s: %s]", answer.Job, answer.Status)
	label := string(answer.Job)
	if timing := jobTiming(answer.ElapsedSeconds, answer.TimeoutSeconds); timing != "" {
		label += " (" + timing + ")"
	}
	switch {
	case answer.Repeated:
		state = fmt.Sprintf("[job %s is still running; you already checked it this turn. Dyna wakes you when it ends.]", label)
		answer.Output = state
		return FormatText(state, answer)
	case answer.Running && answer.MessageArrived:
		state = fmt.Sprintf("[job %s] %s%s", label, answer.Interrupt.Sender(), SteppedNote)
	case answer.Running && moved && answer.Waits:
		state = fmt.Sprintf("[job %s] %s", label, WorkerMovedNote)
	case answer.Running && moved:
		state = fmt.Sprintf("[job %s] %s", label, MovedNote)
	case answer.Running && answer.Waits:
		state = fmt.Sprintf("[job %s is still running.]", label)
	case answer.Running:
		state = fmt.Sprintf("[job %s is still running. Do not check it again: Dyna wakes you with its result when it ends. Do other work now.]", label)
	}
	return FormatText(strings.TrimLeft(strings.TrimRight(answer.Output, " \t\r\n")+"\n"+state, " \t\r\n"), answer)
}

// FormatJobs formats the job list for the model, one line a job with the running ones first, and returns both the display
// text and the structured JSON, which keeps whole commands.
func FormatJobs(list Jobs) (string, json.RawMessage, error) {
	var running, ended []string
	for _, row := range list.Jobs {
		status, lines := row.Status, &ended
		if row.Status == "running" {
			lines = &running
			if timing := jobTiming(row.ElapsedSeconds, row.TimeoutSeconds); timing != "" {
				status += " (" + timing + ")"
			}
		}
		title := strings.Join(strings.Fields(cmp.Or(row.Description, row.Command)), " ")
		if runes := []rune(title); len(runes) > titleLimit {
			title = string(runes[:titleLimit]) + "…"
		}
		if row.Host != "" {
			title = "on " + string(row.Host) + ": " + title
		}
		*lines = append(*lines, string(row.Job)+"\t"+status+"\t"+title)
	}
	return FormatText(strings.Join(append(running, ended...), "\n"), list)
}

// FormatText truncates long text to its tail, writes the full text to a temp file when cut, and marshals answer.
func FormatText(text string, answer any) (string, json.RawMessage, error) {
	structured, err := json.Marshal(answer)
	if err != nil {
		return "", nil, err
	}
	if len(text) > OutputLimit {
		limit := OutputLimit
		cut := sdk.TruncateTail(text, sdk.TruncationOptions{MaxBytes: &limit})
		name := make([]byte, 16)
		_, _ = rand.Read(name)
		path := filepath.Join(os.TempDir(), "dyna-output-"+hex.EncodeToString(name)+".txt")
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			return "", nil, err
		}
		text = fmt.Sprintf("%s\n\n[Output cut to the last %s of %s. Full output: %s (read it with offset/limit)]", cut.Content, sdk.FormatSize(cut.OutputBytes), sdk.FormatSize(cut.TotalBytes), path)
	}
	return text, structured, nil
}
