package pig

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// TranscriptItem keeps the raw tool-call ID, a steer's delivery and a read's image bytes outside the wire contract.
type TranscriptItem struct {
	contract.TranscriptItem
	CallID    string
	Delivery  contract.DeliverySeq
	ImageData string // base64, set only when the item was asked for by ID
}

// transcriptImageMedia lists what a read row may show. A box writes its own transcript, so the recorded type is not trusted.
func transcriptImageMedia(media string) bool {
	switch media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// ReadTranscript decodes complete Pi records and masks their content.
func ReadTranscript(r io.ReadSeeker, deliveries map[contract.DeliverySeq]contract.TurnID, source, fullItem string, skip, limit int) ([]TranscriptItem, int, bool, error) {
	return readTranscript(r, deliveries, source, fullItem, skip, limit, 16<<20)
}

func readTranscript(r io.ReadSeeker, deliveries map[contract.DeliverySeq]contract.TurnID, source, fullItem string, skip, limit int, maxRecord int64) ([]TranscriptItem, int, bool, error) {
	return readTranscriptMode(r, deliveries, nil, source, fullItem, skip, limit, maxRecord, pageItems)
}

type transcriptMode uint8

const (
	pageItems transcriptMode = iota
	recentItems
	recentPositions
)

func readTranscriptMode(r io.ReadSeeker, deliveries map[contract.DeliverySeq]contract.TurnID, steers map[contract.DeliverySeq]bool, source, fullItem string, skip, limit int, maxRecord int64, mode transcriptMode) ([]TranscriptItem, int, bool, error) {
	removed, err := transcriptRemovedMessages(r)
	if err != nil {
		return nil, 0, false, err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, 0, false, err
	}
	reader := bufio.NewReaderSize(r, 64<<10)
	var items []*TranscriptItem
	seen := 0
	more := false
	calls := map[string]*TranscriptItem{}
	var latestText *TranscriptItem
	// update is a prompt update waiting for the input it came before, which names its turn.
	var update *TranscriptItem
	var turn contract.TurnID
	var lastAt time.Time
	// keep counts the next item and makes room for it in the page.
	keep := func(item *TranscriptItem) bool {
		if fullItem != "" {
			return item.ID == fullItem
		}
		if seen < skip {
			seen++
			return false
		}
		seen++
		item.Index = seen - 1
		if len(items) >= limit {
			more = true
			if mode == pageItems {
				return false
			}
			drop := 0
			if items[drop] == latestText && len(items) > 1 {
				drop++
			}
			delete(calls, items[drop].ID)
			items = append(items[:drop], items[drop+1:]...)
		}
		return true
	}
	for lineNo := 1; ; lineNo++ {
		var line []byte
		var size int64
		oversized := false
		for {
			part, err := reader.ReadSlice('\n')
			size += int64(len(part))
			if !oversized && size <= maxRecord {
				line = append(line, part...)
			} else {
				oversized = true
				line = nil
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				result := make([]TranscriptItem, len(items))
				for i, item := range items {
					if mode == recentPositions {
						result[i].Index, result[i].Kind, result[i].At = item.Index, item.Kind, item.At
					} else {
						result[i] = *item
					}
				}
				return result, seen, more, nil
			}
			if err != nil {
				return nil, seen, more, err
			}
			break
		}
		if oversized {
			if turn != "" {
				id := fmt.Sprintf("large:%s:%d", source, lineNo)
				if fullItem == "" {
					if seen >= skip && len(items) < limit {
						items = append(items, &TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: id, Index: seen, Turn: turn, Kind: contract.TranscriptTooLarge, At: lastAt, Bytes: size}})
					} else if seen >= skip {
						more = true
					}
					seen++
				} else if id == fullItem {
					items = append(items, &TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: id, Index: seen, Turn: turn, Kind: contract.TranscriptTooLarge, At: lastAt, Bytes: size}})
				}
			}
			continue
		}
		var entry struct {
			Type, ID     string
			Timestamp    time.Time
			TokensBefore int64
			Message      struct {
				Role, DeliveryID, ToolCallID string
				IsError                      bool
				Content                      json.RawMessage
				Diagnostics                  []struct{ Error struct{ Name string } }
				Details                      struct {
					Diff  string
					Calls []struct {
						Name, Args, Status, Error string
						DurationMs                *int64
					}
				}
			}
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		if entry.Type == "compaction" && turn != "" {
			item := TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: transcriptItemID(entry.ID), Turn: turn, Kind: contract.TranscriptCompaction, At: entry.Timestamp, Tokens: entry.TokensBefore}}
			if keep(&item) {
				items = append(items, &item)
			}
		}
		if entry.Type == "custom_message" && bytes.Contains(line, []byte(`"`+ContextUpdateType+`"`)) {
			// An update of only volatile sections, which nearly every turn has, is not shown, so it takes no place on a page.
			if at, sections, ok := ParseContextUpdate(line); ok && slices.ContainsFunc(sections, func(section contract.PromptSectionChange) bool {
				return !slices.Contains(contract.VolatilePromptSections, section.Name)
			}) {
				update = &TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: transcriptItemID(entry.ID), Kind: contract.TranscriptContext, At: at, Sections: sections}}
			}
			continue
		}
		if entry.Type != "message" {
			continue
		}
		lastAt = entry.Timestamp
		m := entry.Message
		before := update
		update = nil
		if m.Role == "user" {
			id, _ := strconv.ParseInt(m.DeliveryID, 10, 64)
			delivery := contract.DeliverySeq(id)
			turn = deliveries[delivery]
			// Workflow agents read inputs from the file itself: only they map delivery zero, and each input has its own Pi entry ID.
			if delivery == 0 && turn != "" {
				if text := userText(m.Content); text != "" {
					item := TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: transcriptItemID(entry.ID), Turn: turn, Kind: contract.TranscriptSteer, At: entry.Timestamp, Text: harness.Mask(text)}}
					if keep(&item) {
						if item.ID != fullItem && len(item.Text) > 8192 {
							item.Text, item.More = strings.ToValidUTF8(item.Text[:8192], ""), true
						}
						items = append(items, &item)
					}
				}
				continue
			}
			if before != nil && turn != "" {
				before.Turn = turn
				if keep(before) {
					if before.ID != fullItem {
						for i := range before.Sections {
							var cut bool
							before.Sections[i].Diff, cut = CutPromptDiff(before.Sections[i].Diff)
							before.More = before.More || cut
						}
					}
					items = append(items, before)
				}
			}
			if turn != "" && steers[delivery] {
				item := TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: "steer:" + m.DeliveryID, Turn: turn, Kind: contract.TranscriptSteer, At: entry.Timestamp}, Delivery: delivery}
				if keep(&item) {
					items = append(items, &item)
				}
			}
			continue
		}
		if m.Role == "assistant" && turn != "" && removed[entry.ID] {
			// Pi dropped this attempt from the model's context, so the thread shows that it failed and nothing it said.
			marker := TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: transcriptItemID(entry.ID), Turn: turn, Kind: contract.TranscriptAttemptFailed, At: entry.Timestamp}}
			for _, diagnostic := range m.Diagnostics {
				if diagnostic.Error.Name != "" {
					marker.ErrorName = diagnostic.Error.Name
					break
				}
			}
			name := harness.Mask(marker.ErrorName)
			marker.ErrorName = strings.ToValidUTF8(name[:min(64, len(name))], "")
			if keep(&marker) {
				items = append(items, &marker)
			}
		} else if m.Role == "assistant" && turn != "" {
			var blocks []struct {
				Type, ID, Name, Text, Thinking string
				Arguments                      json.RawMessage
			}
			if json.Unmarshal(m.Content, &blocks) != nil {
				continue
			}
			for n, b := range blocks {
				item := TranscriptItem{TranscriptItem: contract.TranscriptItem{ID: transcriptItemID(entry.ID + ":" + strconv.Itoa(n)), Turn: turn, At: entry.Timestamp}}
				switch b.Type {
				case "text":
					if b.Text == "" {
						continue
					}
					item.Kind = contract.TranscriptText
				case "thinking":
					if b.Thinking == "" {
						continue
					}
					item.Kind = contract.TranscriptThinking
				case "toolCall":
					item.Kind, item.ID = contract.TranscriptTool, transcriptItemID(b.ID)
				default:
					continue
				}
				if !keep(&item) {
					continue
				}
				items = append(items, &item)
				if item.Kind == contract.TranscriptText {
					latestText = &item
				}
				// Posts need only this window's original indexes and times. Don't render
				// assistant content or register calls whose results will never be shown.
				if mode == recentPositions {
					continue
				}
				switch item.Kind {
				case contract.TranscriptText:
					item.Text = harness.Mask(b.Text)
				case contract.TranscriptThinking:
					item.Text = harness.Mask(b.Thinking)
				case contract.TranscriptTool:
					calls[item.ID] = &item
					item.Tool, item.Arguments = clipToolName(harness.Mask(b.Name)), harness.Mask(string(b.Arguments))
					if b.Name == contract.ExecTool {
						item.Tool = "codemode" // the app's name for a script's row
						if command, ok := contract.ExecCommand(b.Arguments); ok {
							data, _ := json.Marshal(command)
							item.Tool, item.Arguments = "bash", harness.Mask(string(data))
						}
					}
					if item.Tool == "codemode" {
						var args struct{ Code, Title string }
						if json.Unmarshal(b.Arguments, &args) == nil {
							item.Script = harness.Mask(args.Code)
							item.Title, _ = harness.MaskPreview(args.Title, 200)
						}
					}
					if len(b.ID) <= 4096 {
						item.CallID = b.ID
					}
				}
				if item.ID != fullItem {
					item.More = len(item.Text) > 8192 || len(item.Arguments) > 8192 || len(item.Script) > 8192
					if len(item.Script) > 8192 {
						item.Script = strings.ToValidUTF8(item.Script[:8192], "")
					}
					if len(item.Text) > 8192 {
						item.Text = strings.ToValidUTF8(item.Text[:8192], "")
					}
					if len(item.Arguments) > 8192 {
						item.Arguments = strings.ToValidUTF8(item.Arguments[:8192], "")
					}
				}
			}
		} else if m.Role == "toolResult" {
			item, ok := calls[transcriptItemID(m.ToolCallID)]
			if !ok {
				continue
			}
			var blocks []struct{ Type, Text, Data, MimeType string }
			if json.Unmarshal(m.Content, &blocks) != nil {
				continue
			}
			var text []string
			for _, b := range blocks {
				if b.Type == "text" {
					text = append(text, b.Text)
				}
				if b.Type == "image" && item.Tool == "read" && item.Image == nil && b.Data != "" && transcriptImageMedia(b.MimeType) {
					item.Image = &contract.TranscriptImage{Item: item.ID, Media: b.MimeType, Bytes: int64(base64.StdEncoding.DecodedLen(len(b.Data)))}
					if item.ID == fullItem {
						item.ImageData = b.Data
					}
				}
			}
			item.Failed = m.IsError
			output := strings.Join(text, "\n")
			if item.ID == fullItem {
				item.Output = harness.Mask(output)
			} else {
				var clipped bool
				item.Output, clipped = harness.MaskPreview(output, 1024)
				item.More = item.More || clipped
			}
			if item.Tool == "codemode" {
				// Bound JSON bytes, including escaped control characters, for older-item pages.
				callBytes := 0
				for i, call := range m.Details.Calls {
					if i == 256 {
						item.CallsOmitted += len(m.Details.Calls) - i
						break
					}
					status := contract.TranscriptCallStatus(call.Status)
					switch status {
					case contract.TranscriptCallRunning, contract.TranscriptCallOK, contract.TranscriptCallError, contract.TranscriptCallCancelled:
					default:
						continue
					}
					tool := clipToolName(harness.Mask(call.Name))
					target := strings.TrimPrefix(ActivityLabel(call.Name, json.RawMessage(call.Args)), call.Name)
					target = strings.TrimSpace(harness.Mask(target))
					if len(target) > 1024 {
						target = strings.ToValidUTF8(target[:1024], "")
					}
					callError := harness.Mask(call.Error)
					if len(callError) > 1024 {
						callError = strings.ToValidUTF8(callError[:1024], "")
					}
					preview := contract.TranscriptCall{Tool: tool, Target: target, Status: status, DurationMs: call.DurationMs, Error: callError}
					encoded, _ := json.Marshal(preview)
					if callBytes+len(encoded)+1 > 16<<10 {
						item.CallsOmitted += len(m.Details.Calls) - i
						break
					}
					callBytes += len(encoded) + 1
					item.Calls = append(item.Calls, preview)
				}
			}
			// Pi records applied edit details separately from the result text.
			if (item.Tool == "edit" || item.Tool == "write") && !m.IsError {
				item.Diff = harness.Mask(m.Details.Diff)
			}
			item.Ended = &entry.Timestamp
			if item.ID != fullItem && len(item.Diff) > 8192 {
				item.Diff = strings.ToValidUTF8(item.Diff[:8192], "")
				item.More = true
			}
		}
	}
}

// transcriptRemovedMessages finds the entries Pi's context_edit records omit from the model's context, with no replacement.
// An edit follows the entry it removes, so a reader that builds items as it goes cannot know; this pass reads the range first.
func transcriptRemovedMessages(r io.Reader) (map[string]bool, error) {
	reader := bufio.NewReaderSize(r, 64<<10)
	removed := map[string]bool{}
	for {
		line, err := reader.ReadSlice('\n')
		for err == bufio.ErrBufferFull { // an edit record is a few hundred bytes, so a longer line is no edit
			line = nil
			_, err = reader.ReadSlice('\n')
		}
		if bytes.Contains(line, []byte("\"context_edit\"")) {
			var edit struct {
				Type, TargetID string
				Replacement    *struct{ Content json.RawMessage }
			}
			if json.Unmarshal(line, &edit) == nil && edit.Type == "context_edit" && edit.Replacement == nil {
				removed[edit.TargetID] = true
			}
		}
		if err == io.EOF {
			return removed, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// TranscriptStep keeps the Work tab compatible until the thread replaces it.
func TranscriptStep(item contract.TranscriptItem) contract.TranscriptStep {
	label := harness.Mask(ActivityLabel(item.Tool, json.RawMessage(item.Arguments)))
	if runes := []rune(label); len(runes) > 80 {
		label = string(runes[:79]) + "…"
	}
	return contract.TranscriptStep{Turn: item.Turn, Tool: item.Tool, Label: label, Started: item.At, Ended: item.Ended, Failed: item.Failed, Preview: item.Output, Image: item.Image}
}

func transcriptItemID(id string) string {
	if len(id) <= 256 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("sha256:%x", sum)
}

func clipToolName(name string) string {
	if len(name) <= 256 {
		return name
	}
	return strings.ToValidUTF8(name[:256], "")
}

// userText is the text of a user message: Pi records a string or a list of blocks.
func userText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
