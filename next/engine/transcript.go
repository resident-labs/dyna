package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/engine/contextview"
	"github.com/resident-labs/dyna/harness/pig"

	"path/filepath"

	"github.com/resident-labs/dyna/engine/store"

	"github.com/resident-labs/dyna/contract"
)

// TranscriptAppend stores a box's transcript bytes at the acknowledged offset.
// Bytes below the offset are already stored, so only the part past it is written.
func (s *Service) TranscriptAppend(ctx context.Context, caller contract.Principal, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.TranscriptAppendResponse{}, forbidden()
	}
	if !filepath.IsLocal(req.Path) || req.Offset < 0 {
		return contract.TranscriptAppendResponse{}, invalid("transcript path must be local and offset must not be negative")
	}
	room, err := s.store.TranscriptRoom(ctx, caller.Session)
	if err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	acked, err := s.store.TranscriptOffset(ctx, caller.Session, req.Path)
	if err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	if req.Offset > acked {
		return contract.TranscriptAppendResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "transcript chunk starts past the acknowledged offset"}
	}
	name := filepath.Join(s.layout.Transcripts(room, caller.Session), req.Path)
	// A copy shorter than its acknowledgment is gone, as for a session open across the move to room folders. Writing at the
	// offset would leave a hole that reads as a transcript, so the answer rewinds the box, which still has the whole file.
	if info, err := os.Stat(name); acked > 0 && (errors.Is(err, os.ErrNotExist) || err == nil && info.Size() < acked) {
		if err := s.store.ResetTranscriptOffset(ctx, caller.Session, req.Path); err != nil {
			return contract.TranscriptAppendResponse{}, failure(err)
		}
		return contract.TranscriptAppendResponse{}, nil
	}
	end := req.Offset + int64(len(req.Bytes))
	if end <= acked {
		// A previous attempt may have acknowledged bytes before saving progress.
		if acked > 0 {
			file, err := os.Open(name)
			if err != nil {
				return contract.TranscriptAppendResponse{}, failure(err)
			}
			err = s.syncWorkflowProgress(ctx, caller.Session, req.Path, file, acked)
			_ = file.Close()
			if err != nil {
				return contract.TranscriptAppendResponse{}, failure(err)
			}
		}
		return contract.TranscriptAppendResponse{AckedOffset: acked}, nil
	}
	var file *os.File
	err = s.roomWrite(ctx, room, func() error {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		var err error
		if file, err = os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0600); err != nil {
			return err
		}
		if _, err := file.WriteAt(req.Bytes[acked-req.Offset:], acked); err != nil {
			return err
		}
		return file.Sync()
	})
	if file != nil {
		defer file.Close()
	}
	if err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}

	var found []contract.EventBody
	if err := s.indexTranscript(ctx, caller.Session, req.Path, file, acked, end, &found); err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	if err := s.syncWorkflowProgress(ctx, caller.Session, req.Path, file, end); err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	if err := s.syncWorkflow2Progress(ctx, caller, req.Path, file, end); err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	// The bytes are stored, so a failure here is logged: refusing the append would send them, and the events, again.
	for _, body := range found {
		event, err := s.event(room, caller, body)
		if err == nil {
			err = s.store.RecordEvent(ctx, event)
		}
		if err != nil {
			log.Printf("transcript %s: record %s: %v", caller.Session, body.EventType(), err)
		}
	}
	turns, err := s.store.TranscriptTurnsIntersecting(ctx, caller.Session, req.Path, acked, end)
	if err != nil {
		return contract.TranscriptAppendResponse{}, failure(err)
	}
	for _, turn := range turns {
		event, err := s.event(room, caller, contract.TranscriptChanged{Session: caller.Session, Turn: turn})
		if err != nil {
			return contract.TranscriptAppendResponse{}, failure(err)
		}
		s.live.Publish(room, event, true)
	}

	return contract.TranscriptAppendResponse{AckedOffset: end}, nil
}

// syncWorkflowProgress advances a running step through complete records only. The
// durable high-water mark survives a lost engine copy and the box's full resync.
// Callers hold transcriptMu; status reads only the stored aggregates.
func (s *Service) syncWorkflowProgress(ctx context.Context, session contract.SessionID, path string, file *os.File, end int64) error {
	stored, err := s.store.WorkflowProgress(ctx, session, path)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if end <= stored.Offset {
		return nil
	}
	delta, consumed, err := pig.ReadProgress(io.NewSectionReader(file, stored.Offset, end-stored.Offset))
	if err != nil {
		return err
	}
	if consumed == 0 {
		return nil
	}
	next := stored
	next.Offset += consumed
	next.ToolCalls += delta.ToolCalls
	next.Usage.InputTokens += delta.Usage.InputTokens
	next.Usage.OutputTokens += delta.Usage.OutputTokens
	next.Usage.CacheReadTokens += delta.Usage.CacheReadTokens
	next.Usage.CacheWriteTokens += delta.Usage.CacheWriteTokens
	if delta.LastActivity.After(next.LastActivity) {
		next.LastActivity = delta.LastActivity
	}
	return s.store.SetWorkflowProgress(ctx, session, path, stored.Offset, next)
}

// TranscriptFetch reads only bytes committed for the calling session.
func (s *Service) TranscriptFetch(ctx context.Context, caller contract.Principal, req contract.TranscriptFetchRequest) (contract.TranscriptFetchResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.TranscriptFetchResponse{}, forbidden()
	}
	if !filepath.IsLocal(req.Path) || req.Offset < 0 {
		return contract.TranscriptFetchResponse{}, invalid("invalid transcript path or offset")
	}
	room, err := s.store.TranscriptRoom(ctx, caller.Session)
	if err != nil {
		return contract.TranscriptFetchResponse{}, failure(err)
	}
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	ack, err := s.store.TranscriptOffset(ctx, caller.Session, req.Path)
	if err != nil {
		return contract.TranscriptFetchResponse{}, failure(err)
	}
	if req.Offset > ack {
		return contract.TranscriptFetchResponse{}, invalid("offset past acknowledged transcript")
	}
	f, err := os.Open(filepath.Join(s.layout.Transcripts(room, caller.Session), req.Path))
	if err != nil {
		return contract.TranscriptFetchResponse{}, failure(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return contract.TranscriptFetchResponse{}, failure(err)
	}
	if info.Size() < ack {
		return contract.TranscriptFetchResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "transcript file is shorter than its acknowledged offset"}
	}
	buf := make([]byte, min(ack-req.Offset, 1<<20))
	if len(buf) > 0 {
		if _, err := f.ReadAt(buf, req.Offset); err != nil {
			return contract.TranscriptFetchResponse{}, failure(err)
		}
	}
	return contract.TranscriptFetchResponse{Bytes: buf}, nil
}

// indexTranscript records complete user records and the file acknowledgment in one transaction, and adds to found the
// tool.failed and session.prompt_updated bodies the new records show. A prompt update comes just before the input it went
// with, so the turn of that input starts at the update, and the update's event names that turn. Each append revisits only the
// record the last one split, so an update waits for its input in promptUpdates.
func (s *Service) indexTranscript(ctx context.Context, session contract.SessionID, path string, file *os.File, acked, end int64, found *[]contract.EventBody) error {
	start := int64(0)
	if acked > 0 {
		const window = 16 << 20
		from := max(0, acked-window)
		buf := make([]byte, acked-from)
		if _, err := file.ReadAt(buf, from); err != nil {
			return err
		}
		if at := bytes.LastIndexByte(buf, '\n'); at >= 0 {
			start = from + int64(at) + 1
		} else {
			start = from
		}
	}
	deliveries, err := s.store.TranscriptDeliveries(ctx, session)
	if err != nil {
		return err
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, start, end-start), 64<<10)
	var starts []store.TranscriptTurnStart
	pos := start
	for {
		recordStart := pos
		var line []byte
		oversized := false
		for {
			part, e := reader.ReadSlice('\n')
			pos += int64(len(part))
			if !oversized && len(line)+len(part) <= 16<<20 {
				line = append(line, part...)
			} else {
				oversized = true
				line = nil
			}
			if e == bufio.ErrBufferFull {
				continue
			}
			if e == io.EOF {
				return s.store.CommitTranscriptOffset(ctx, session, path, end, starts)
			}
			if e != nil {
				return e
			}
			break
		}
		if oversized {
			continue
		}
		agents := strings.HasPrefix(path, agentsFolder)
		if (bytes.Contains(line, []byte(`"toolCall"`)) || bytes.Contains(line, []byte(`"isError":true`))) && !agents {
			s.noteToolCalls(session, line, found)
		}
		if bytes.Contains(line, []byte(`"`+pig.ContextUpdateType+`"`)) && !agents {
			if at, sections, ok := pig.ParseContextUpdate(line); ok {
				update := promptUpdate{path: path, start: recordStart}
				// An update older than ten minutes is a transcript sent again, as after a rewind, and reports nothing.
				if s.now().Sub(at) <= 10*time.Minute {
					for _, section := range sections {
						if !slices.Contains(contract.VolatilePromptSections, section.Name) {
							section.Diff, _ = pig.CutPromptDiff(section.Diff)
							update.sections = append(update.sections, section)
						}
					}
				}
				if s.promptUpdates == nil {
					s.promptUpdates = map[contract.SessionID]promptUpdate{}
				}
				s.promptUpdates[session] = update
				continue
			}
		}
		var entry struct {
			Type    string `json:"type"`
			Message struct {
				Role       string `json:"role"`
				DeliveryID string `json:"deliveryId"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		update, waiting := s.promptUpdates[session]
		waiting = waiting && update.path == path
		if waiting {
			delete(s.promptUpdates, session)
		}
		var turn contract.TurnID
		if entry.Type == "message" && entry.Message.Role == "user" {
			if id, err := strconv.ParseInt(entry.Message.DeliveryID, 10, 64); err == nil {
				turn = deliveries[contract.DeliverySeq(id)]
			}
		}
		if waiting && len(update.sections) > 0 {
			*found = append(*found, contract.SessionPromptUpdated{Session: session, Turn: turn, Sections: update.sections})
		}
		if turn != "" {
			start := recordStart
			if waiting {
				start = update.start
			}
			starts = append(starts, store.TranscriptTurnStart{Turn: turn, Start: start})
		}
	}
}

// promptUpdate is a prompt update in a session's transcript waiting for the record after it: the input that names its turn.
// Sections are the ones its event lists, none when it reports nothing.
type promptUpdate struct {
	path     string
	start    int64
	sections []contract.PromptSectionChange
}

// seenCall is a tool call waiting for its result, kept so a failure can name its arguments and model.
type seenCall struct{ model, args string }

// maxSeenCalls bounds the calls a session keeps waiting; results that succeed are not read, so the map is cleared when full.
const maxSeenCalls = 256

// noteToolCalls remembers an assistant record's tool calls and turns a failed tool result into a tool.failed body. A record
// older than ten minutes is a transcript sent again, as after a rewind, and reports nothing. The caller holds transcriptMu.
func (s *Service) noteToolCalls(session contract.SessionID, line []byte, found *[]contract.EventBody) {
	var entry struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Message   struct {
			Role       string `json:"role"`
			Model      string `json:"model"`
			ToolCallID string `json:"toolCallId"`
			ToolName   string `json:"toolName"`
			IsError    bool   `json:"isError"`
			Content    []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ID        string          `json:"id"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "message" {
		return
	}
	message := entry.Message
	calls := s.toolCalls[session]
	switch {
	case message.Role == "assistant":
		for _, part := range message.Content {
			if part.Type != "toolCall" {
				continue
			}
			if calls == nil {
				if s.toolCalls == nil {
					s.toolCalls = map[contract.SessionID]map[string]seenCall{}
				}
				calls = map[string]seenCall{}
				s.toolCalls[session] = calls
			}
			if len(calls) >= maxSeenCalls {
				clear(calls)
			}
			calls[part.ID] = seenCall{model: message.Model, args: contextview.Excerpt(string(part.Arguments), 600)}
		}
	case message.Role == "toolResult" && message.IsError:
		call := calls[message.ToolCallID]
		delete(calls, message.ToolCallID)
		if s.now().Sub(entry.Timestamp) > 10*time.Minute {
			return
		}
		var text []string
		for _, part := range message.Content {
			if part.Type == "text" {
				text = append(text, part.Text)
			}
		}
		*found = append(*found, contract.ToolFailed{Session: session, Tool: message.ToolName, Model: call.model, Args: call.args, Error: headTail(strings.Join(strings.Fields(strings.Join(text, " ")), " "), 300)})
	}
}

// headTail keeps the first and last n runes of a long error: codemode prints the script's output first and its error last.
func headTail(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= 2*n {
		return text
	}
	return string(runes[:n]) + " … " + string(runes[len(runes)-n:])
}
