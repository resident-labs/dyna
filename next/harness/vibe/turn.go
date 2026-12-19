package vibe

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/handoff"
	"github.com/resident-labs/dyna/harness/pig"
)

type turn struct {
	id      contract.TurnID
	cancel  context.CancelFunc
	queue   []contract.TurnInput
	current *reply
}
type reply struct {
	text      strings.Builder
	message   string
	calls     map[string]string
	live      bool // user entries are in the mirror
	held      []map[string]any
	err       error
	compacted string
}

// The live preamble replaces the hello snapshot. The exact-generation
// baseline follows the native session across a clean idle checkpoint.
func (h *Harness) context() map[string]string {
	sections := map[string]string{string(contract.ContextPreamble): h.cfg.Instructions}
	for _, s := range h.sections {
		sections[string(s.Key)] = s.Text
	}
	sections["preamble"] += fmt.Sprintf("\n%s\n%s\nYou are running in Dyna via Vibe as %s. Use only the configured MCP tools.", h.cfg.ModelInstructions, h.cfg.ToolInstructions, h.cfg.Model.ID)
	return sections
}

func (h *Harness) writeContext(text *strings.Builder, current map[string]string) map[string]any {
	if h.baseline == nil {
		fmt.Fprintf(text, "<dyna_instructions>\n%s\n</dyna_instructions>\n", current["preamble"])
		for _, s := range h.sections {
			if s.Key != contract.ContextPreamble {
				fmt.Fprintf(text, "<external_%s>\n%s\n</external_%s>\n", s.Key, s.Text, s.Key)
			}
		}
		return nil
	}
	var changes []string
	for _, key := range slices.Sorted(maps.Keys(current)) {
		old, ok := h.baseline[key]
		if !ok {
			changes = append(changes, "New section "+key+":\n"+current[key])
		} else if old != current[key] {
			changes = append(changes, "Changed section "+key+":\n"+acp.SectionHunks(old, current[key]))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(h.baseline)) {
		if _, ok := current[key]; !ok {
			changes = append(changes, "Removed section "+key+".")
		}
	}
	if len(changes) == 0 {
		return nil
	}
	content, update := pig.ContextUpdate(changes, current)
	text.WriteString(content)
	text.WriteByte('\n')
	return update
}

// Vibe's slash commands and file mentions run before model dispatch. Quote
// every turn, not just the opening prompt, and break @path tokens even in
// context and carried history. Attachments come exclusively from compute.
func (h *Harness) blocks(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, current map[string]string) ([]map[string]any, map[string]any, error) {
	var text strings.Builder
	update := h.writeContext(&text, current)
	for i, input := range inputs {
		body := input.Text
		if i == 0 && h.carried != "" {
			body = handoff.Prompt(h.carried, body)
		}
		fmt.Fprintf(&text, "<user_request>\n%s\n</user_request>\n", body)
	}
	blocks := []map[string]any{{"type": "text", "text": strings.ReplaceAll(text.String(), "@", "@\u200b")}}
	images, err := h.images(ctx, id, inputs)
	return append(blocks, images...), update, err
}

func (h *Harness) Start(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	result := contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted, Usage: contract.Usage{Model: h.cfg.Model.ID}}
	h.lifecycle.Lock()
	connected := h.p != nil && !h.closed
	h.lifecycle.Unlock()
	h.mu.Lock()
	if !connected || h.turn != nil || len(inputs) == 0 || !h.bound || h.StateLost() {
		h.mu.Unlock()
		return result, ErrSetup
	}
	prompt, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &turn{id: id, cancel: cancel}
	h.turn = t
	h.mu.Unlock()
	for {
		err := h.prompt(prompt, t, inputs, started, &result)
		h.mu.Lock()
		if err != nil || result.Outcome != contract.TurnCompleted || len(t.queue) == 0 || prompt.Err() != nil {
			h.turn = nil
			h.mu.Unlock()
			return result, err
		}
		inputs, t.queue, started = t.queue, nil, nil
		h.mu.Unlock()
	}
}

func (h *Harness) prompt(ctx context.Context, t *turn, inputs []contract.TurnInput, started func(), result *contract.TurnEnded) error {
	if h.lastCompaction != "" && h.baseline == nil && h.cfg.RestoreSkills != nil {
		fresh, err := h.cfg.RestoreSkills.AfterCompaction(ctx, h.sections)
		if ctx.Err() != nil {
			result.Outcome = contract.TurnStopped
			return nil
		}
		if err != nil {
			return err
		}
		h.sections = fresh
	}
	current := h.context()
	blocks, update, err := h.blocks(ctx, t.id, inputs, current)
	if ctx.Err() != nil {
		result.Outcome = contract.TurnStopped
		return nil
	}
	if err != nil {
		return err
	}
	r := &reply{calls: map[string]string{}}
	h.mu.Lock()
	t.current = r
	h.mu.Unlock()
	p := h.p
	// A CLI can be blocked even on the initial write. Bound both cancel and
	// the prompt join. Never reuse the session if no terminal reply arrived.
	settled := make(chan struct{})
	stopped := make(chan struct{})
	wait, finish := context.WithCancel(context.WithoutCancel(ctx))
	defer finish()
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		timer := time.AfterFunc(h.cfg.CancelTimeout, func() { finish(); _ = p.Kill() })
		defer timer.Stop()
		_ = p.Notify("session/cancel", map[string]any{"sessionId": h.session})
		<-settled
	})
	defer func() {
		close(settled)
		if !stop() {
			<-stopped
		}
	}()
	pending, err := p.Start("session/prompt", map[string]any{"sessionId": h.session, "prompt": blocks})
	if err != nil {
		h.lost.Store(true)
		return errors.New("Vibe prompt transport failed")
	}
	if update != nil {
		if err := h.appendEntry(update); err != nil {
			h.lost.Store(true)
			return err
		}
	}
	for _, input := range inputs {
		if err := h.record(map[string]any{"role": "user", "deliveryId": strconv.FormatInt(int64(input.Delivery), 10), "content": []map[string]any{{"type": "text", "text": input.Text}}}); err != nil {
			h.lost.Store(true)
			return err
		}
	}
	h.mu.Lock()
	r.live = true
	for _, m := range r.held {
		r.write(h, m)
	}
	r.held = nil
	wasSent := h.sent
	carried := h.carried
	h.sent = true
	h.carried = ""
	h.mu.Unlock()
	if !wasSent && carried == "" {
		if err := h.save(); err != nil {
			h.lost.Store(true)
			return err
		}
	}
	if started != nil {
		started()
	}
	var response struct {
		StopReason string
		Usage      struct{ InputTokens, OutputTokens, CachedReadTokens int64 }
	}
	err = pending.Wait(wait, &response)
	h.mu.Lock()
	t.current = nil
	h.mu.Unlock()
	if r.err != nil {
		h.lost.Store(true)
		return r.err
	}
	var rpc *acp.Error
	reason := "stop"
	switch {
	case errors.As(err, &rpc):
		result.Outcome, result.Cause = contract.TurnFailed, contract.CauseHarnessFailed
		result.Error, result.ModelRetryAfterSeconds = promptFailure(rpc, time.Now())
		if result.ModelRetryAfterSeconds > 0 {
			result.Cause = contract.CauseModelFailed
		}
		reason = "error"
	case err != nil || response.StopReason == "":
		h.lost.Store(true)
		return errors.New("Vibe prompt ended without a reply")
	case response.StopReason == "cancelled":
		result.Outcome = contract.TurnStopped
		reason = "aborted"
	case response.StopReason == "max_tokens":
		result.Outcome, result.Cause, result.Error = contract.TurnFailed, contract.CauseOutputLimit, "Vibe reached its output limit"
		reason = "error"
	case response.StopReason != "end_turn":
		result.Outcome, result.Cause, result.Error = contract.TurnFailed, contract.CauseHarnessFailed, "Vibe stopped before completing the turn"
		reason = "error"
	}
	h.mu.Lock()
	if r.compacted != "" {
		h.lastCompaction = r.compacted
		h.baseline = nil
	} else if result.Outcome == contract.TurnCompleted {
		h.baseline = current
	}
	h.mu.Unlock()
	if err := h.save(); err != nil {
		h.lost.Store(true)
		return err
	}
	u := response.Usage
	result.Usage = result.Usage.Plus(contract.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CachedReadTokens})
	final := r.text.String()
	result.LastText = final
	result.Final = acp.JoinReply(result.Final, final)
	if final != "" {
		result.ClosingTexts = append(result.ClosingTexts, final)
	}
	r.write(h, map[string]any{"role": "assistant", "stopReason": reason, "content": []map[string]any{{"type": "text", "text": final}}})
	if r.err != nil {
		h.lost.Store(true)
	}
	return r.err
}

// A prompt may receive tool calls before its user entries have been written.
// Once those entries land, stream results rather than retaining every image
// and diff until the end of the prompt.
func (r *reply) write(h *Harness, m map[string]any) {
	if !r.live {
		r.held = append(r.held, m)
	} else if r.err == nil {
		r.err = h.record(m)
	}
}

// The reader calls notify in wire order. In particular, history replayed by
// session/load has no active prompt and never becomes a reply or a tool call.
func (h *Harness) notify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var m struct {
		SessionID string
		Update    struct {
			SessionUpdate, MessageID, ToolCallID, Status, Kind string
			Content, RawInput, RawOutput                       json.RawMessage
			Meta                                               struct {
				Tool       string `json:"tool_name"`
				Checkpoint string `json:"checkpoint_kind"`
			} `json:"_meta"`
		}
	}
	if json.Unmarshal(params, &m) != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.turn
	if t == nil || t.current == nil || m.SessionID != h.session {
		return
	}
	r, u := t.current, m.Update
	switch u.SessionUpdate {
	case "agent_message_chunk":
		var content struct{ Type, Text string }
		if json.Unmarshal(u.Content, &content) == nil && content.Type == "text" {
			if r.text.Len() != 0 && u.MessageID != r.message {
				r.text.WriteString("\n\n")
			}
			r.message = u.MessageID
			r.text.WriteString(content.Text)
		}
	case "tool_call", "tool_call_update":
		id := u.ToolCallID
		if id == "" {
			return
		}
		// Vibe 3.2.0 projects its public history checkpoints as tool events
		// (acp/session_updates.py). A failed compaction is also terminal. The
		// details, not a title, token count or intermediate status, settle it.
		if u.Meta.Checkpoint == "compaction" {
			if u.Status == "completed" && id != h.lastCompaction && id != r.compacted {
				raw := u.RawInput
				if u.SessionUpdate == "tool_call_update" {
					raw = u.RawOutput
				}
				var details struct {
					Trigger string
					Error   *json.RawMessage
				}
				if json.Unmarshal(raw, &details) == nil && (details.Trigger == "automatic" || details.Trigger == "manual") && details.Error == nil {
					r.compacted = id
				}
			}
			return
		}
		name, seen := r.calls[id]
		if !seen {
			name = u.Meta.Tool
			if tool, ok := strings.CutPrefix(name, "sandbox_"); ok {
				if h.mirrorSandbox {
					r.calls[id] = "" // ignore status-only updates for the same call
					return
				}
				name = pig.MCPToolName("sandbox", tool)
			} else if tool, ok := strings.CutPrefix(name, "dyna_"); ok {
				name = pig.MCPToolName("dyna", tool)
			} else if name == "" {
				name = u.Kind
			}
			r.calls[id] = name
			h.startTool(t, id, name, u.RawInput)
		}
		if name != "" && (u.Status == "completed" || u.Status == "failed") {
			r.calls[id] = ""
			text := string(harness.MaskJSON(jsontext.Value(u.RawOutput)))
			h.finishTool(t, id, name, contract.ToolResult{IsError: u.Status == "failed", Content: []contract.ToolContent{{Type: "text", Text: text}}})
		}
	}
}

// MirrorSandbox binds each MCP request to this prompt, not merely the turn:
// Vibe can run several sequential prompts for a single turn.
func (h *Harness) MirrorSandbox() func() acp.Sandbox {
	h.mu.Lock()
	h.mirrorSandbox = true
	h.mu.Unlock()
	return func() acp.Sandbox {
		h.mu.Lock()
		t := h.turn
		var r *reply
		if t != nil {
			r = t.current
		}
		h.mu.Unlock()
		return acp.Sandbox{
			Vision: h.Vision,
			Start: func(req contract.ToolRequest) bool {
				h.mu.Lock()
				defer h.mu.Unlock()
				if r == nil || h.turn != t || t.current != r || t.id != req.Turn {
					return false
				}
				h.startTool(t, req.Call, req.Tool, req.Args)
				return true
			},
			Finish: func(req contract.ToolRequest, result contract.ToolResult) {
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.turn == t && t.current == r {
					h.finishTool(t, req.Call, req.Tool, result)
				}
			},
		}
	}
}

func (h *Harness) startTool(t *turn, id, name string, input json.RawMessage) {
	r := t.current
	var content []map[string]any
	if r.text.Len() != 0 {
		content = append(content, map[string]any{"type": "text", "text": r.text.String()})
		r.text.Reset()
	}
	content = append(content, pig.ToolCallBlock(id, name, input))
	r.write(h, map[string]any{"role": "assistant", "content": content, "stopReason": "toolUse"})
	if h.cfg.Activity != nil {
		h.cfg.Activity(t.id, contract.ActivityTool, pig.ActivityLabel(name, input))
	}
}

func (h *Harness) finishTool(t *turn, id, name string, result contract.ToolResult) {
	t.current.write(h, pig.ToolResultMessage(id, name, result))
	if h.cfg.Finished != nil {
		h.cfg.Finished(t.id, contract.ToolFinished{Call: id, Failed: result.IsError})
	}
}
