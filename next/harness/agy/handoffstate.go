package agy

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
)

// A handoff is what a fresh native session starts from: the recovery notice, or the engine's binding. It has a generation (the
// engine's) and a status, kept in agy-session.json with the session it belongs to. Every place that decides about a handoff goes
// through this file: planOpen at Open, and handoffMove for each change after it.
//
//	pending   the history waits for the first prompt that can carry it
//	sending   a prompt carrying it was built, and written to agy or about to be; agy has not answered it
//	accepted  agy took it (or there was nothing to carry): never given again
//	cleared   /clear dropped it: never given again
//
// A generation seen again is the session already opened for it, never a second one (T3 keeps one handoff record per transfer).
const (
	handoffPending  = "pending"
	handoffSending  = "sending"
	handoffAccepted = "accepted"
	handoffCleared  = "cleared"
)

// handoffOpen is what Open starts from: the session file's state and what the caller asked for.
type handoffOpen struct {
	fresh             bool // open a new native session instead of resuming the stored one
	text, gen, status string
	notice            string
}

// planOpen decides, from the stored state and the request, how Open starts. delivered says the mirror records the stored
// generation as taken by agy: a crash between the answer and the session file.
func planOpen(c Config, meta sessionMeta, delivered bool) handoffOpen {
	stored, status, text := meta.Gen, meta.Status, meta.Handoff
	if status == "" && text != "" {
		status = handoffPending
	}
	if status == handoffSending && delivered {
		status, text = handoffAccepted, ""
	}
	p := handoffOpen{fresh: c.New, gen: stored, status: status, text: text}
	switch {
	case c.New && (meta.Mirror == "" || c.HandoffGen != stored || c.HandoffGen == ""):
		// A new intent starts a fresh session with its own history, whatever the stored state was, uncertain or not. With no handoff
		// requested it starts blank.
		p.text, p.gen, p.status = c.Handoff, c.HandoffGen, handoffPending
		if c.Handoff == "" {
			p.status = handoffAccepted // an explicit generation with no history still stands for the session it opened
			if c.HandoffGen == "" {
				p.status = ""
			}
		}
	case status == handoffSending && text != "":
		// The history was on its way to agy when the last run ended: it may or may not have arrived. T3 replaces the native thread
		// (ContextHandoffDeliveryUncertainError); so does this, and gives the history again.
		p.fresh, p.status = true, handoffPending
		p.notice = "the earlier conversation may not have reached agy; a new session is opened and it is handed over again"
	default:
		p.fresh = false // the same generation again is its session
	}
	if p.status == handoffAccepted && p.text != "" || p.status == handoffCleared {
		p.text = ""
	}
	return p
}

// Serialize the snapshot and rename with prompt receipts and compactions: a late
// write must not restore the previous baseline or overwrite a newer handoff.
func (h *Harness) writeState() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.writeStateLocked()
}

func (h *Harness) writeStateLocked() error {
	return writeMeta(h.cfg.SessionDir, sessionMeta{
		SessionID: h.sessionID, Mirror: filepath.Base(h.mirrorPath()),
		Handoff: h.handoff, Gen: h.gen, Status: h.hstatus, Cleared: h.cleared,
		Sections: h.told.context, Runtime: h.told.runtime, Restore: h.told.restore, Tools: h.told.tools, ToolMode: h.told.mode,
	})
}

// handoffMove changes the handoff's status and saves it. Accepted also writes the mirror's line for the generation, first, so a
// crash between the two does not give the history again. Moving to accepted or cleared drops the text.
func (h *Harness) handoffMove(to string) error {
	h.mu.Lock()
	h.hstatus = to
	if to == handoffAccepted || to == handoffCleared {
		h.handoff = ""
	}
	gen := h.gen
	h.mu.Unlock()
	if to == handoffAccepted {
		line, _ := json.Marshal(map[string]any{"type": "handoff", "gen": gen})
		h.fm.Lock()
		path := h.mirror
		h.fm.Unlock()
		if file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
			log.Printf("agy: record the handoff as delivered: %v", err)
		} else {
			file.Write(append(line, '\n'))
			file.Close()
		}
	}
	return h.writeState()
}

// markCleared records that a /clear left every other session file behind: a handoff starts from the current mirror.
func (h *Harness) markCleared() error {
	keep := filepath.Base(h.mirrorPath())
	h.mu.Lock()
	h.cleared = clearedWith(h.cfg.SessionDir, keep, h.cleared)
	h.mu.Unlock()
	return h.writeState()
}
