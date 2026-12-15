package pig

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// ContextUpdateType is the custom type of PiG's prompt update message (coding/session_context_updates.go).
const ContextUpdateType = "context_update"

// ContextUpdate pairs a prompt diff with its hidden PiG entry. ACP harnesses record
// the entry immediately before the user message that received the update.
func ContextUpdate(changes []string, sections map[string]string) (string, map[string]any) {
	content := "[Context update]\n" + strings.Join(changes, "\n\n") + "\n[/Context update]"
	return content, ContextUpdateEntry(content, sections)
}

// ContextUpdateEntry records the exact text sent, with the resulting snapshot.
func ContextUpdateEntry(content string, sections map[string]string) map[string]any {
	return map[string]any{"type": "custom_message", "customType": ContextUpdateType, "content": content, "display": false, "details": map[string]any{"sections": maps.Clone(sections)}}
}

// ParseContextUpdate reads a prompt update from a session file line: a custom_message entry of ContextUpdateType whose content
// is what the model read, "[Context update]\n" and the changes joined by blank lines, and whose details hold the sections the
// model then holds. A change is "Changed section NAME:" and its unified hunks, "New section NAME:" and its whole text, or
// "Removed section NAME.". A new section's text is matched against the recorded sections, so text that looks like a header is
// read as text. Diffs are masked and whole. A line that is not an update, or whose content does not read this way, gives false.
func ParseContextUpdate(line []byte) (time.Time, []contract.PromptSectionChange, bool) {
	var entry struct {
		Type       string    `json:"type"`
		Timestamp  time.Time `json:"timestamp"`
		CustomType string    `json:"customType"`
		Content    string    `json:"content"`
		Details    struct {
			Sections map[string]string `json:"sections"`
		} `json:"details"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "custom_message" || entry.CustomType != ContextUpdateType || entry.Details.Sections == nil {
		return time.Time{}, nil, false
	}
	body, opened := strings.CutPrefix(entry.Content, "[Context update]\n")
	body, closed := strings.CutSuffix(body, "\n[/Context update]")
	if !opened || !closed {
		return time.Time{}, nil, false
	}
	lines := strings.Split(body, "\n")
	var changes []contract.PromptSectionChange
	for i := 0; i < len(lines); {
		header := lines[i]
		i++
		if name, ok := strings.CutPrefix(header, "Removed section "); ok && strings.HasSuffix(name, ".") {
			changes = append(changes, contract.PromptSectionChange{Name: strings.TrimSuffix(name, "."), Change: contract.PromptSectionRemoved})
			continue
		}
		if name, ok := strings.CutPrefix(header, "New section "); ok && strings.HasSuffix(name, ":") {
			name = strings.TrimSuffix(name, ":")
			text, held := entry.Details.Sections[name]
			n := strings.Count(text, "\n") + 1
			if !held || i+n > len(lines) || strings.Join(lines[i:i+n], "\n") != text {
				return time.Time{}, nil, false
			}
			diff := "@@ -0,0 +1," + strconv.Itoa(n) + " @@\n+" + strings.Join(lines[i:i+n], "\n+")
			changes = append(changes, contract.PromptSectionChange{Name: name, Change: contract.PromptSectionAdded, Added: n, Diff: maskDiff(diff)})
			i += n
			continue
		}
		if name, ok := strings.CutPrefix(header, "Changed section "); ok && strings.HasSuffix(name, ":") {
			change := contract.PromptSectionChange{Name: strings.TrimSuffix(name, ":"), Change: contract.PromptSectionChanged}
			start := i
			// Every hunk line starts with its mark, so a blank line ends the diff.
			for ; i < len(lines) && lines[i] != "" && strings.IndexByte("@ +-\\", lines[i][0]) >= 0; i++ {
				switch lines[i][0] {
				case '+':
					change.Added++
				case '-':
					change.Removed++
				}
			}
			change.Diff = maskDiff(strings.Join(lines[start:i], "\n"))
			changes = append(changes, change)
			continue
		}
		if header != "" {
			return time.Time{}, nil, false
		}
	}
	return entry.Timestamp, changes, len(changes) > 0
}

// CutPromptDiff cuts a section's diff to contract.MaxPromptDiff at a line, and says whether it did.
func CutPromptDiff(diff string) (string, bool) {
	if len(diff) <= contract.MaxPromptDiff {
		return diff, false
	}
	diff = diff[:contract.MaxPromptDiff]
	if at := strings.LastIndexByte(diff, '\n'); at > 0 {
		return diff[:at], true
	}
	return strings.ToValidUTF8(diff, ""), true
}

// maskDiff masks each line of a diff on its own, after its marker: a secret on a line is still hidden, but masking can
// never take the line after a "key:" for its value, nor a line's marker with it.
func maskDiff(diff string) string {
	lines := strings.Split(diff, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = line[:1] + harness.Mask(line[1:])
		}
	}
	return strings.Join(lines, "\n")
}
