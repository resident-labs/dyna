package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/agy/handoff"
)

// Continue runs a turn the box agent stopped in the middle of, as T3 resumes a thread with no new user text: agy's session is
// resumed and sent "Continue where you left off." (T3 ContextHandoffService), and the turn runs as any other, with the prompt in
// the mirror's ledger.
func (h *Harness) Continue(ctx context.Context, id contract.TurnID, started func()) (contract.TurnEnded, error) {
	return h.Start(ctx, id, []contract.TurnInput{{Text: "Continue where you left off."}}, started)
}

// Recover reports the turn settled only if the mirror shows it finished: after the turn's first input, the last entry is an
// assistant message that ends the turn, with no tool call. Otherwise the runner calls Continue.
func (h *Harness) Recover(id contract.TurnID, inputs []contract.TurnInput) (contract.TurnEnded, bool, error) {
	if len(inputs) == 0 {
		return contract.TurnEnded{Turn: id}, false, errors.New("recovery needs at least one input")
	}
	file, err := os.Open(h.mirrorPath())
	if errors.Is(err, os.ErrNotExist) {
		return contract.TurnEnded{Turn: id}, false, nil
	}
	if err != nil {
		return contract.TurnEnded{Turn: id}, false, err
	}
	defer file.Close()
	want := strconv.FormatInt(int64(inputs[0].Delivery), 10)
	found, kept, final, stopped := false, "", "", false
	reader := bufio.NewReaderSize(file, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // EOF; a line left unfinished by a crash is not read
		}
		var entry struct {
			Type    string
			Message struct {
				Role       string
				DeliveryID string
				StopReason string
				Detached   bool
				Content    []struct{ Type, Text string }
			}
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "message" {
			continue
		}
		m := entry.Message
		if m.Detached {
			continue // what agy did on its own after the turn is no part of it, whatever the turn's ending was
		}
		if m.Role == "user" && m.DeliveryID == want {
			found, kept, final, stopped = true, "", "", false
			continue
		}
		if !found {
			continue
		}
		if m.Role == "user" {
			kept, final, stopped = joinReply(kept, final), "", false
			continue
		}
		final, stopped = "", false
		if m.Role == "assistant" && m.StopReason == "aborted" {
			stopped = true // the turn was stopped; nothing is left to continue
		} else if m.Role == "assistant" && m.StopReason == "error" {
			// A failed turn is never a finished one, whatever text came before it: the retry wake reuses the delivery ids.
		} else if m.Role == "assistant" {
			text, tool := "", false
			for _, b := range m.Content {
				tool = tool || b.Type == "toolCall"
				if b.Type == "text" {
					text = joinReply(text, b.Text)
				}
			}
			if !tool {
				final = text
			}
		}
	}
	if found && stopped {
		return contract.TurnEnded{Turn: id, Outcome: contract.TurnStopped}, true, nil
	}
	if !found || final == "" {
		return contract.TurnEnded{Turn: id}, false, nil
	}
	final = joinReply(kept, final)
	return contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted, Final: final, LastText: final}, true, nil
}

// SetPromptSections keeps the sections: a later change reaches agy as a block at the head of the next prompt.
func (h *Harness) SetPromptSections(_ context.Context, sections []contract.ContextSection) error {
	h.mu.Lock()
	h.sections = h.sections[:0]
	for _, section := range sections {
		if section.Key == contract.ContextPreamble {
			// A warm worker's hello predates the engine restart.
			h.cfg.Instructions = section.Text
			continue
		}
		h.sections = append(h.sections, section)
	}
	h.mu.Unlock()
	return nil
}

// TransferModel sets the model and thought level with session/set_config_option. A model agy does not list is refused.
func (h *Harness) TransferModel(ctx context.Context, id contract.TurnID, model contract.ModelChoice, _ int, instructions string) (harness.ModelTransfer, error) {
	if err := h.Connect(ctx); err != nil {
		return harness.ModelTransfer{}, err
	}
	h.mu.Lock()
	previous, p := h.cfg.Model, h.p
	h.cfg.Model = model
	h.mu.Unlock()
	if h.Activity != nil {
		h.Activity(id, contract.ActivityModel, "changing model")
	}
	if err := h.applyModel(ctx, p); err != nil {
		h.mu.Lock()
		h.cfg.Model = previous
		h.mu.Unlock()
		// The model may have changed on agy before the thought level failed: put the previous one back, so agy and Dyna agree.
		_ = h.applyModel(ctx, p)
		return harness.ModelTransfer{}, err
	}
	h.mu.Lock()
	h.modelText = instructions
	h.mu.Unlock()
	path := "switched"
	if previous == model {
		path = "unchanged"
	}
	return harness.ModelTransfer{Path: path}, nil
}

// Compact sends /compact as a prompt, only if agy lists the command and the last prompt's context was over the size.
func (h *Harness) Compact(ctx context.Context, over int64) (harness.Compaction, error) {
	h.mu.Lock()
	before, listed, blocked := h.context, h.commands["compact"], h.blocked
	h.mu.Unlock()
	// A /compact prompt is a request to Google, which a session whose last turn ended in a limit, a verification or a refusal of the
	// account would only meet again (root ruling 5).
	if !listed || blocked || before <= over {
		return harness.Compaction{}, nil
	}
	if err := h.Connect(ctx); err != nil {
		return harness.Compaction{}, err
	}
	h.mu.Lock()
	p, sid := h.p, h.sessionID
	h.used = 0 // the usage_update after the compaction is what it left
	h.mu.Unlock()
	var res struct {
		StopReason string `json:"stopReason"`
		Usage      struct {
			InputTokens       int64 `json:"inputTokens"`
			OutputTokens      int64 `json:"outputTokens"`
			CachedReadTokens  int64 `json:"cachedReadTokens"`
			CachedWriteTokens int64 `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	if err := p.client.Call(ctx, "session/prompt", map[string]any{"sessionId": sid, "prompt": []map[string]any{{"type": "text", "text": "/compact"}}}, &res); err != nil {
		return harness.Compaction{}, h.exitError("compact", err, p)
	}
	if res.StopReason != "end_turn" {
		return harness.Compaction{}, fmt.Errorf("agy /compact ended with %q", res.StopReason)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// What agy was told is gone from its context, so the next prompt carries it again (T3 compactionMarkers).
	if err := h.resetTold(); err != nil {
		return harness.Compaction{}, err
	}
	u := res.Usage
	return harness.Compaction{
		Compacted: true, TokensBefore: before, TokensAfter: h.used,
		Usage: contract.Usage{InputTokens: u.InputTokens + u.CachedReadTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CachedReadTokens, CacheWriteTokens: u.CachedWriteTokens},
	}, nil
}

// NewConversation opens a new agy session and a new mirror file. An empty conversation stays as it is.
func (h *Harness) NewConversation(ctx context.Context) error {
	if err := h.Connect(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	// /clear drops a handoff that was not delivered, whatever the mirror holds; the generation stays, so the same one replayed does not
	// bring it back.
	h.mu.Lock()
	gen, pending := h.gen, h.handoff != ""
	h.mu.Unlock()
	if gen != "" || pending {
		if err := h.handoffMove(handoffCleared); err != nil {
			return err
		}
	}
	if info, err := os.Stat(h.mirrorPath()); err == nil && info.Size() > 0 {
		if err := h.newSession(ctx, p, "", gen); err != nil {
			return err
		}
	}
	return h.markCleared()
}

// Generation is the engine generation of the handoff the session holds, "" before any.
func (h *Harness) Generation() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen
}

// Bind opens the conversation the engine binds a turn to. A new generation is a new agy session that starts from the binding's recovery
// and summary, kept in agy-session.json until agy takes the prompt that carries them; the same generation again is the session opened
// for it.
func (h *Harness) Bind(ctx context.Context, binding contract.ConversationStart) error {
	if binding.Generation == h.Generation() {
		return nil
	}
	return h.freshConversation(ctx, handoff.Carried(binding), binding.Generation)
}

// NewConversationForce opens a new session even when the conversation has entries.
func (h *Harness) NewConversationForce(ctx context.Context) error {
	h.mu.Lock()
	gen := h.gen
	h.mu.Unlock()
	return h.freshConversation(ctx, "", gen)
}

// freshConversation opens a new session that starts from the handoff, if there is one.
func (h *Harness) freshConversation(ctx context.Context, carried, gen string) error {
	if err := h.Connect(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	p := h.p
	h.mu.Unlock()
	return h.newSession(ctx, p, carried, gen)
}

// newSession opens a new agy session for gen that starts from carried. With nothing to carry, a conversation a /clear began stays
// cleared.
func (h *Harness) newSession(ctx context.Context, p *process, carried, gen string) error {
	mirror := h.mirrorPath()
	h.mu.Lock()
	// Open already started a fresh runtime session. Its first binding only
	// has to persist the generation and context before Start can use it.
	first := !h.cfg.LegacyBox && h.gen == "" && gen != ""
	// A session that cannot open, or whose state cannot be saved, leaves the conversation it would have replaced, in memory and in
	// agy-session.json: the generation is not taken until its session is, so the same generation again tries anew.
	prevGen, prevHandoff, prevStatus, prevID, prevTold := h.gen, h.handoff, h.hstatus, h.sessionID, h.told
	restore := func(err error) error {
		h.mu.Lock()
		h.gen, h.handoff, h.hstatus, h.sessionID, h.told = prevGen, prevHandoff, prevStatus, prevID, prevTold
		h.mu.Unlock()
		h.fm.Lock()
		h.mirror = mirror
		h.fm.Unlock()
		return errors.Join(err, h.writeState())
	}
	// openSession saves the new identity before applying the model. Never
	// pair that identity with the old conversation's prompt baseline.
	h.told = told{gen: h.told.gen + 1}
	h.handoff, h.gen = carried, gen
	switch {
	case carried != "":
		h.hstatus = handoffPending
	case h.hstatus == handoffCleared:
	case gen != "":
		h.hstatus = handoffAccepted
	default:
		h.hstatus = ""
	}
	h.mu.Unlock()
	if first {
		if err := h.writeState(); err != nil {
			return restore(err)
		}
		return nil
	}
	if err := h.openSession(ctx, p, ""); err != nil {
		return restore(err)
	}
	h.delivered.mu.Lock()
	h.delivered.path, h.delivered.read, h.delivered.seen = "", 0, nil
	h.delivered.mu.Unlock()
	h.mu.Lock()
	h.context, h.used, h.broken = 0, 0, false
	h.mu.Unlock()
	return nil
}
