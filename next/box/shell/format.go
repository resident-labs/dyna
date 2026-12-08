package shell

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MichaelKinsy/PiG/extensions/sdk"
)

const (
	// OutputLimit is what the model reads of a long output; the whole output goes to a file.
	OutputLimit = 12 << 10
	MovedNote   = "The job is in the background. You can end your turn and Dyna will wake you when it completes."
	SteppedNote = " sent you a message, so this command moved to the background, where it keeps running. job output reads its new output, and Dyna will wake you when it completes."
	// AbortedNote is bash's answer when the turn was stopped during the call. The job server keeps a command that had
	// started, in the background, whether it runs in the box or on a host.
	AbortedNote = "The turn was stopped while this call ran, so its answer was dropped. A command that had started keeps running in the background; job list shows it, and Dyna will wake you when it completes."
)

// FormatResult formats one job's state for the model and returns both the display text and the structured JSON.
// A nonzero exit is not a tool error, since grep finding nothing is one: the text says the code.
func FormatResult(answer Result, moved bool) (string, json.RawMessage, error) {
	state := fmt.Sprintf("[job %s: %s]", answer.Job, answer.Status)
	switch {
	case answer.Repeated:
		state = fmt.Sprintf("[job %s is still running; you already checked it this turn. End your turn: Dyna wakes you when it ends.]", answer.Job)
		answer.Output = state
		return FormatText(state, answer)
	case answer.Running && answer.MessageArrived:
		state = fmt.Sprintf("[job %s] %s%s", answer.Job, answer.Interrupt.Sender(), SteppedNote)
	case answer.Running && moved:
		state = fmt.Sprintf("[job %s] %s", answer.Job, MovedNote)
	case answer.Running:
		state = fmt.Sprintf("[job %s is still running. Do not check it again: Dyna wakes you with its result when it ends. Do other work now, or end your turn.]", answer.Job)
	}
	return FormatText(strings.TrimLeft(strings.TrimRight(answer.Output, " \t\r\n")+"\n"+state, " \t\r\n"), answer)
}

// FormatJobs formats the job list for the model and returns both the display text and the structured JSON.
func FormatJobs(list Jobs) (string, json.RawMessage, error) {
	lines := make([]string, len(list.Jobs))
	for i, row := range list.Jobs {
		command := row.Command
		if row.Host != "" {
			command = "on " + string(row.Host) + ": " + command
		}
		lines[i] = string(row.Job) + "\t" + row.Status + "\t" + command
	}
	return FormatText(strings.Join(lines, "\n"), list)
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
