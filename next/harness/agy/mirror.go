package agy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
)

// The mirror is a Pi-format session file, <SessionDir>/agy-<n>.jsonl, that the harness writes from agy's updates, so the
// box's transcript reader, activity and delivery ledger read an agy session as they read a Pi one. A user entry carries
// the delivery it holds and is written once agy has been sent the prompt. After a crash an input can arrive twice, and
// is never lost.

var mirrorName = regexp.MustCompile(`^agy-(\d+)\.jsonl$`)

// SessionMeta is <SessionDir>/agy-session.json: the agy conversation and the mirror file that records it.
type SessionMeta struct {
	SessionID string `json:"sessionId"`
	Mirror    string `json:"mirror"`
	// The acknowledged baseline belongs to this native conversation, not the CLI process.
	// Older "sections" used untagged values, so resume them with a full PiG head once.
	Sections       map[string]string `json:"promptSections,omitempty"`
	Runtime        string            `json:"runtime,omitempty"`
	Restore        bool              `json:"restoreAfterCompaction,omitempty"`
	LastCheckpoint int               `json:"lastCheckpoint,omitempty"`
	// Handoff is the earlier conversation a fresh session has yet to be given: it stays until agy has accepted the prompt that carried it.
	Handoff string `json:"handoff,omitempty"`
	// Gen is the generation of the handoff the session was opened for, pending or delivered.
	Gen string `json:"handoffGen,omitempty"`
	// Status is the handoff's state (handoffstate.go). A restart that finds it sending cannot tell whether agy took the history.
	Status string `json:"handoffStatus,omitempty"`
	// Cleared names the session files a /clear left behind, from either harness: a handoff reads none of them. The files stay for the
	// transcript. It is a set, not a position: file names carry no order across harnesses and a modification time moves.
	Cleared []string `json:"cleared,omitempty"`
}

// ClearedFiles are the session files in dir that a /clear left behind, whichever harness cleared. The box never reads inside the
// profile folder: this is the file this harness keeps in the session folder. An unreadable record is an error, never "no clear": a history sent without the boundary would carry what a /clear dropped.
func ClearedFiles(dir string) ([]string, error) {
	meta, err := readMeta(dir)
	return meta.Cleared, err
}

// MarkCleared records a /clear in dir: every session file there but keep, the one the new conversation writes, is left behind. Pi's /clear
// calls it; agy's own marks the same set. It is for a box whose agy harness is not running, which would otherwise overwrite it.
func MarkCleared(dir, keep string) error {
	meta, err := readMeta(dir)
	if err != nil {
		return err
	}
	meta.Cleared = clearedWith(dir, keep, meta.Cleared)
	return writeMeta(dir, meta)
}

// clearedWith adds to cleared every conversation file in dir but keep.
func clearedWith(dir, keep string, cleared []string) []string {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if name := entry.Name(); filepath.Ext(name) == ".jsonl" && name != keep && !slices.Contains(cleared, name) {
			cleared = append(cleared, name)
		}
	}
	return cleared
}

// CanResume checks a refresh against the same binding and delivery receipt
// as Prepare. The supervisor supplies a mirror opened beneath its scratch mount.
func (meta SessionMeta) CanResume(generation, mirror string, file *os.File) bool {
	return meta.matches(generation, mirror) && (meta.Status != handoffSending || deliveredIn(file, generation))
}

func (meta SessionMeta) matches(generation, mirror string) bool {
	return generation == meta.Gen && strings.TrimSpace(meta.SessionID) != "" &&
		mirrorName.MatchString(meta.Mirror) && mirror == meta.Mirror && !slices.Contains(meta.Cleared, meta.Mirror) &&
		slices.Contains([]string{handoffAccepted, handoffCleared, handoffPending, handoffSending}, meta.Status)
}

func verifyResume(c Config, meta SessionMeta) error {
	if !meta.matches(c.HandoffGen, filepath.Base(c.Resume)) || c.Resume != filepath.Join(c.SessionDir, meta.Mirror) {
		return ErrStateLost
	}
	info, err := os.Lstat(c.Resume)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return ErrStateLost
	}
	return err
}

func readMeta(dir string) (SessionMeta, error) {
	var meta SessionMeta
	path := filepath.Join(dir, "agy-session.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return meta, nil
	}
	if err != nil {
		return meta, err
	}
	if !info.Mode().IsRegular() {
		return meta, errors.New("invalid agy session metadata")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	return meta, json.Unmarshal(data, &meta)
}

func writeMeta(dir string, meta SessionMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "agy-session.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "agy-session.json"))
}

// nextMirror names the file after the newest one in dir.
func nextMirror(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	highest := 0
	for _, entry := range entries {
		if m := mirrorName.FindStringSubmatch(entry.Name()); m != nil {
			n, _ := strconv.Atoi(m[1])
			highest = max(highest, n)
		}
	}
	return filepath.Join(dir, fmt.Sprintf("agy-%d.jsonl", highest+1)), nil
}

// record appends one Pi message entry to the mirror.
func (h *Harness) record(message map[string]any) error {
	return h.appendEntry(map[string]any{"type": "message", "message": message})
}

// appendEntry appends one Pi session entry to the mirror, with its ID and time.
func (h *Harness) appendEntry(entry map[string]any) error {
	h.fm.Lock()
	path := h.mirror
	h.entries++
	entry["id"] = strconv.FormatInt(h.nonce, 36) + "-" + strconv.FormatInt(h.entries, 36)
	h.fm.Unlock()
	entry["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}

// recordEnding writes how a turn that did not finish ended, as Pi writes an assistant message with stopReason "error" or "aborted".
// Recover reads it: a turn ending in one is not settled.
func (h *Harness) recordEnding(reason, message string) {
	entry := map[string]any{"role": "assistant", "content": []map[string]any{}, "stopReason": reason}
	if message != "" {
		entry["errorMessage"] = safeMessage(message)
	}
	if err := h.record(entry); err != nil {
		log.Printf("agy: record the turn's ending: %v", err)
	}
}

// recordInputs writes what agy was sent.
func (h *Harness) recordInputs(inputs []contract.TurnInput) error {
	for _, input := range inputs {
		entry := map[string]any{
			"role":       "user",
			"deliveryId": strconv.FormatInt(int64(input.Delivery), 10),
			"content":    []map[string]any{{"type": "text", "text": input.Text}},
		}
		err := h.record(entry)
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *Harness) Delivered(_ context.Context, id contract.DeliverySeq) (bool, error) {
	return h.delivered.Contains(h.mirrorPath(), id)
}

// handoffDelivered reports whether the mirror records that agy took the handoff of this generation: a line of its own, written once
// the prompt that carried it was answered, which the transcript readers pass over.
func handoffDelivered(path, gen string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	return deliveredIn(file, gen)
}

func deliveredIn(file *os.File, gen string) bool {
	// Acceptance is written immediately before the metadata transition. If
	// its complete record isn't in this tail, the outcome remains unknown.
	info, err := file.Stat()
	if err != nil {
		return false
	}
	const limit = 64 << 10
	offset := max(0, info.Size()-limit)
	reader := bufio.NewReader(io.NewSectionReader(file, offset, limit))
	if offset != 0 {
		reader.ReadBytes('\n') // discard a possibly partial first line
	}
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return false
		}
		if bytes.Contains(line, []byte(`"type":"handoff"`)) {
			var entry struct{ Type, Gen string }
			if json.Unmarshal(line, &entry) == nil && entry.Type == "handoff" && entry.Gen == gen {
				return true
			}
		}
	}
}

// handoffResult settles a handoff by what agy answered the prompt that carried it (T3 ContextHandoffDelivery.ts persists the delivery as
// pending around the injection and restores it when the provider refused the prompt before consuming it):
//   - agy took it (a result, or an error of its own): the handoff is delivered, and the mirror says so;
//   - agy refused the prompt as invalid (-32600 to -32602), so it never consumed it: the handoff is pending again, for the next prompt;
//   - no answer (the process went, the connection broke): whether agy took it cannot be known. T3 replaces the native thread
//     (ContextHandoffDeliveryUncertainError), and so does this: the next Start opens a fresh session and hands the history over again.
//     The old session may have had it too, which costs tokens; it is never lost.
func (h *Harness) handoffResult(err error) {
	var rpc *acp.Error
	rejected := errors.As(err, &rpc)
	switch {
	case err != nil && !rejected:
		h.mu.Lock()
		h.broken = true // the conversation is replaced; the history stays sending, and is given to the replacement
		h.mu.Unlock()
	case rejected && rpc.Code >= -32602 && rpc.Code <= -32600:
		if err := h.handoffMove(handoffPending); err != nil {
			log.Printf("agy: restore the handoff: %v", err)
		}
	default:
		if err := h.handoffMove(handoffAccepted); err != nil {
			log.Printf("agy: record the handoff as delivered: %v", err)
		}
	}
}
