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
	messages  []map[string]any
	compacted bool
}

// The live preamble replaces the hello snapshot. The exact-generation
// baseline follows the native session across a clean idle checkpoint.
func (h *Harness) context() map[string]string {
	sections := map[string]string{"preamble": h.cfg.Instructions}
	for _, s := range h.sections {
		sections[string(s.Key)] = s.Text
	}
	sections["preamble"] += fmt.Sprintf("\n%s\n%s\nYou are running in Dyna via Vibe as %s. Use only the configured MCP tools.", h.cfg.ModelInstructions, h.cfg.ToolInstructions, h.cfg.Model.ID)
	return sections
}

func (h *Harness) writeContext(text *strings.Builder) {
	current := h.context()
	if h.baseline == nil {
		fmt.Fprintf(text, "<dyna_instructions>\n%s\n</dyna_instructions>\n", current["preamble"])
		for _, s := range h.sections {
			if s.Key != "preamble" {
				fmt.Fprintf(text, "<external_%s>\n%s\n</external_%s>\n", s.Key, s.Text, s.Key)
			}
		}
		return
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
	if len(changes) > 0 {
		fmt.Fprintf(text, "[Context update]\n%s\n[/Context update]\n", strings.Join(changes, "\n\n"))
	}
}

// Vibe's slash commands and file mentions run before model dispatch. Quote
// every turn, not just the opening prompt, and break @path tokens even in
// context and carried history. Attachments come exclusively from compute.
func (h *Harness) blocks(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput) ([]map[string]any, error) {
	var text strings.Builder
	h.writeContext(&text)
	for i, input := range inputs {
		body := input.Text
		if i == 0 && h.carried != "" {
			body = handoff.Prompt(h.carried, body)
		}
		fmt.Fprintf(&text, "<user_request>\n%s\n</user_request>\n", body)
	}
	blocks := []map[string]any{{"type": "text", "text": strings.ReplaceAll(text.String(), "@", "@\u200b")}}
	attachments, paths, err := acp.Attachments(inputs, nil, acp.Media{Image: h.p.Capabilities.Prompt.Image})
	if err != nil || len(paths) == 0 {
		return blocks, err
	}
	if h.cfg.ReadFiles == nil {
		return nil, errors.New("Vibe needs a compute file reader")
	}
	files, err := h.cfg.ReadFiles(ctx, id, paths)
	if err != nil {
		return nil, err
	}
	images, err := acp.AttachmentBlocks(attachments, files)
	return append(blocks, images...), err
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
	blocks, err := h.blocks(ctx, t.id, inputs)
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
	for _, input := range inputs {
		if err := h.record(map[string]any{"role": "user", "deliveryId": strconv.FormatInt(int64(input.Delivery), 10), "content": []map[string]any{{"type": "text", "text": input.Text}}}); err != nil {
			h.lost.Store(true)
			return err
		}
	}
	h.mu.Lock()
	h.sent = true
	h.carried = ""
	h.mu.Unlock()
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
	var rpc *acp.Error
	reason := "stop"
	switch {
	case errors.As(err, &rpc):
		result.Outcome, result.Cause, result.Error = contract.TurnFailed, contract.CauseHarnessFailed, "Vibe refused the prompt"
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
	if r.compacted {
		h.baseline = nil
	} else if result.Outcome == contract.TurnCompleted {
		h.baseline = h.context()
	}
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
	r.messages = append(r.messages, map[string]any{"role": "assistant", "stopReason": reason, "content": []map[string]any{{"type": "text", "text": final}}})
	for _, m := range r.messages {
		if err := h.record(m); err != nil {
			h.lost.Store(true)
			return err
		}
	}
	return nil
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
			SessionUpdate, MessageID, ToolCallID, Status, Kind, Title string
			Content, RawInput, RawOutput                              json.RawMessage
			Meta                                                      struct {
				Tool string `json:"tool_name"`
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
		if u.Title == "Compacting conversation history..." {
			r.compacted = true
		}
		id := u.ToolCallID
		if id == "" {
			return
		}
		name, seen := r.calls[id]
		if !seen {
			name = u.Meta.Tool
			if name == "" {
				name = u.Kind
			}
			r.calls[id] = name
			if h.cfg.Activity != nil {
				h.cfg.Activity(t.id, contract.ActivityTool, name)
			}
			var args any
			if len(u.RawInput) > 0 {
				args = json.RawMessage(harness.MaskJSON(jsontext.Value(u.RawInput)))
			}
			content := []map[string]any{}
			if r.text.Len() != 0 {
				content = append(content, map[string]any{"type": "text", "text": r.text.String()})
				r.text.Reset()
			}
			content = append(content, map[string]any{"type": "toolCall", "id": id, "name": name, "arguments": args})
			r.messages = append(r.messages, map[string]any{"role": "assistant", "content": content, "stopReason": "toolUse"})
		}
		if name != "" && (u.Status == "completed" || u.Status == "failed") {
			failed := u.Status == "failed"
			r.calls[id] = ""
			r.messages = append(r.messages, map[string]any{"role": "toolResult", "toolCallId": id, "toolName": name, "isError": failed, "content": []map[string]any{{"type": "text", "text": string(harness.MaskJSON(jsontext.Value(u.RawOutput)))}}})
			if h.cfg.Finished != nil {
				h.cfg.Finished(t.id, contract.ToolFinished{Call: id, Failed: failed})
			}
		}
	}
}
