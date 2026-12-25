package agy

import (
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
)

// acceptingTools also checks prompt identity: a cancelled turn may be retried
// with the same ID. Harness.mu is held.
func (h *Harness) acceptingTools(t *turn) bool {
	return t != nil && h.turn == t && !h.closed && !h.quarantine && t.open > 0 && !t.closing && !t.aborted && !t.stopped && t.err == nil && t.fail == nil
}

// A Stop quarantines a still-settling turn. Never answer for an old session,
// a tool from idle work, or a turn that has already ended.
func (h *Harness) handler() acp.Handler {
	allowed := allowedMCPServers(h.cfg.MCPServers)
	return acp.Handler{
		Active: func(sessionID string) bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return sessionID == h.sessionID && h.acceptingTools(h.turn)
		},
		Allow: func(name string, input json.RawMessage) bool {
			return isAllowedTool(name, input, allowed, h.cfg.SearchWeb)
		},
		Notify: h.notify,
	}
}

// notify folds a session/update into the running turn and the harness's caches.
func (h *Harness) notify(method string, raw json.RawMessage) {
	if method != "session/update" {
		return
	}
	var msg struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind         string          `json:"sessionUpdate"`
			Content      json.RawMessage `json:"content"`
			ID           string          `json:"toolCallId"`
			Name         string          `json:"name"`
			Title        string          `json:"title"`
			ToolKind     string          `json:"kind"`
			Status       string          `json:"status"`
			Input        json.RawMessage `json:"rawInput"`
			Output       json.RawMessage `json:"rawOutput"`
			Used         int64           `json:"used"`
			CompactionID string          `json:"compactionId"`
			Commands     []struct {
				Name string `json:"name"`
			} `json:"availableCommands"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	u := msg.Update
	h.mu.Lock()
	defer h.mu.Unlock()
	// An update of another session, such as a late one of a conversation agy has left, is not this turn's (T3 Protocol:59-76, quirk 2).
	if u.Kind != "available_commands_update" && h.sessionID != "" && msg.SessionID != h.sessionID {
		return
	}
	switch u.Kind {
	case "usage_update":
		h.used = u.Used
	case "available_commands_update":
		h.commands = map[string]bool{}
		for _, c := range u.Commands {
			h.commands[c.Name] = true
		}
	case "compaction_update":
		// agy compacted by itself, or on /compact: what it was told is gone, so the next prompt carries it again. A compaction
		// reported twice counts once (T3 markSessionCompacted, adapter.ts:2755-2782, 8018-8021).
		if u.Status == "completed" && !(u.CompactionID != "" && h.compacted[u.CompactionID]) {
			if u.CompactionID != "" {
				if h.compacted == nil {
					h.compacted = map[string]bool{}
				}
				h.compacted[u.CompactionID] = true
			}
			if err := h.resetTold(); err != nil {
				log.Printf("agy: forget compacted prompt: %v", err)
			}
		}
	}
	// Updates with no turn running are what agy does on its own: a reply to a finished command or a wake. T3 starts a
	// continuation run for them (offerContinuationRun, adapter.ts:6132); Dyna has no turn to attach them to, so they go to the
	// mirror as they come, where the transcript shows them.
	t := h.turn
	if t == nil {
		// After Stop nothing agy does on its own is kept, until the next turn or process (T3 stoppedRunQuarantine, adapter.ts:6139, 6547).
		if h.quarantine {
			return
		}
		if h.idle == nil {
			h.idle = &turn{detached: true, calls: map[string]*call{}, idled: map[string]bool{}, wake: make(chan struct{}, 1), activity: func(contract.TurnID, contract.ActivityKind, string) {}}
		}
		t = h.idle
	}
	t.lastUpdate = time.Now()
	defer t.signal()
	switch u.Kind {
	case "usage_update":
		// Every model reply ends with usage_update, including replies before a steer or with no prompt open (T3 replyEndsWithUsageUpdate).
		t.closeReply()
		if t.open == 0 {
			t.reply = false
		}
		if t == h.idle {
			t.flush(h)
		}
	case "agent_message_chunk", "agent_thought_chunk":
		var c struct{ Text string }
		if json.Unmarshal(u.Content, &c) != nil || c.Text == "" {
			return
		}
		if u.Kind == "agent_thought_chunk" {
			t.answered = true
			t.textClosed = true
			if n := len(t.blocks); n > 0 && t.blocks[n-1].kind == "thinking" {
				t.blocks[n-1].text += c.Text
			} else {
				t.blocks = append(t.blocks, block{kind: "thinking", text: c.Text})
			}
			return
		}
		if t.open == 0 {
			t.reply = true
		}
		if t.textClosed {
			t.cur = acp.JoinReply(t.cur, c.Text)
		} else {
			t.cur += c.Text
		}
		t.last = t.cur
		if n := len(t.blocks); n > 0 && t.blocks[n-1].kind == "text" && !t.textClosed {
			t.blocks[n-1].text += c.Text
		} else {
			t.blocks = append(t.blocks, block{kind: "text", text: c.Text})
		}
		t.textClosed = false
	case "tool_call", "tool_call_update":
		h.toolUpdate(t, u.ID, u.Name, u.Title, u.ToolKind, u.Status, u.Input, u.Output, u.Content)
	}
}

type toolContent struct {
	Content struct{ Text string } `json:"content"`
}

// toolUpdate records a tool call and, when it ends, its result. Harness.mu is held.
func (h *Harness) toolUpdate(t *turn, id, name, title, kind, status string, input, output, content json.RawMessage) {
	c := t.calls[id]
	if c == nil {
		if id == "" {
			return
		}
		if name == "" {
			name = title
		}
		if name == "" {
			name = kind
		}
		var args any
		unwrapped := false
		if server, tool, inner, ok := unwrapMCPTool(name, input, allowedMCPServers(h.cfg.MCPServers)); ok && tool != "" {
			if server == "sandbox" && h.mirrorSandbox {
				// Later updates can carry only the ID and status.
				t.calls[id] = &call{closed: true}
				return
			}
			name = pig.MCPToolName(server, tool)
			args = inner
			unwrapped = true
		} else {
			args = decodeToolArgs(input)
		}
		args = stripSummary(args)
		c = &call{name: name, execute: kind == "execute"}
		// A command that is not a daemon, or a schedule, runs on after the prompt ends (T3 AntigravityProtocol.ts:60-76).
		var in struct{ IsDaemon bool }
		_ = json.Unmarshal(input, &in)
		c.outlives = scheduleTitles[title] || (kind == "execute" && !in.IsDaemon)
		if c.outlives {
			t.outlive++
		}
		t.calls[id] = c
		raw, _ := json.Marshal(args)
		var label string
		if unwrapped {
			label = pig.ActivityLabel(name, raw)
		} else {
			label = name
			if first, _, _ := strings.Cut(title, "\n"); first != "" && first != name {
				label += " " + first
			}
		}
		t.startTool(h, id, name, raw, label)
	}
	if c.closed || (status != "completed" && status != "failed") {
		return
	}
	var out struct {
		Output   string `json:"output"`
		ExitCode *int   `json:"exit_code"`
	}
	parsedOut := len(output) > 0 && json.Unmarshal(output, &out) == nil
	// agy reports run_command as completed even when the shell exits non-zero (T3 AntigravityProtocol.ts #48973).
	failed := status == "failed" || ((c.execute || kind == "execute") && parsedOut && out.ExitCode != nil && *out.ExitCode != 0)
	c.closed, c.failed = true, failed
	if c.outlives {
		t.outlive--
		// A finished background command wakes agy, which replies by itself; the reply's usage_update ends it
		// (T3 wakeOnDetachedRequest, replyEndsWithUsageUpdate).
		if t.open == 0 {
			t.reply = true
		}
	}
	var text []string
	var parts []toolContent
	if json.Unmarshal(content, &parts) == nil {
		for _, p := range parts {
			if p.Content.Text != "" {
				text = append(text, p.Content.Text)
			}
		}
	}
	if len(text) == 0 && len(output) > 0 {
		if parsedOut && out.Output != "" {
			text = append(text, out.Output)
		} else {
			text = append(text, string(output))
		}
	}
	t.finishTool(h, id, c.name, contract.ToolResult{IsError: failed, Content: []contract.ToolContent{{Type: "text", Text: strings.Join(text, "\n")}}})
}

// MirrorSandbox switches sandbox calls from ACP notifications to the actual
// MCP requests. Capture the turn before reading the request, just as for a
// native image steer. A late completion must never write into the next turn.
func (h *Harness) MirrorSandbox() func() acp.Sandbox {
	h.mu.Lock()
	h.mirrorSandbox = true
	h.mu.Unlock()
	return func() acp.Sandbox {
		h.mu.Lock()
		t := h.turn
		h.mu.Unlock()
		return acp.Sandbox{
			SendImage: h.sandboxRead(t),
			Start: func(req contract.ToolRequest) bool {
				h.mu.Lock()
				defer h.mu.Unlock()
				if !h.acceptingTools(t) || t.id != req.Turn {
					return false
				}
				t.lastUpdate = time.Now()
				t.startTool(h, req.Call, req.Tool, req.Args, pig.ActivityLabel(req.Tool, req.Args))
				return true
			},
			Finish: func(req contract.ToolRequest, result contract.ToolResult) {
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.turn == t {
					t.lastUpdate = time.Now()
					t.finishTool(h, req.Call, req.Tool, result)
					t.signal()
				}
			},
		}
	}
}

// startTool writes the call at once, with the text before it: the engine sends that text on, and the call may take long.
func (t *turn) startTool(h *Harness, id, name string, args json.RawMessage, label string) {
	t.answered = true
	t.openCalls++
	t.cur, t.textClosed = "", false
	t.blocks = append(t.blocks, block{kind: "toolCall", call: pig.ToolCallBlock(id, name, args)})
	t.activity(t.id, contract.ActivityTool, label)
	t.flush(h)
}

func (t *turn) finishTool(h *Harness, id, name string, result contract.ToolResult) {
	t.openCalls--
	t.flush(h) // text that came while the tool ran
	message := pig.ToolResultMessage(id, name, result)
	message["detached"] = t.detached
	if err := t.write(h, message); err != nil && t.err == nil {
		t.err = err
	}
	if t.toolFinish != nil {
		t.toolFinish(t.id, contract.ToolFinished{Call: id, Failed: result.IsError})
	}
}

// write appends an entry to the mirror, or holds it while a prompt's inputs are not in the mirror yet: agy's answer can arrive before begin
// has recorded what it answers, and an entry before its turn's user entry belongs to no turn when the mirror is read. Harness.mu is held.
func (t *turn) write(h *Harness, entry map[string]any) error {
	if t.recording > 0 {
		t.held = append(t.held, entry)
		return nil
	}
	return h.record(entry)
}

// recorded ends a prompt's wait for its inputs to be recorded, and writes what was held once no prompt waits.
func (h *Harness) recorded(t *turn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t.recording--
	if t.recording > 0 {
		return
	}
	for _, entry := range t.held {
		if err := h.record(entry); err != nil && t.err == nil {
			t.err = err
		}
	}
	t.held = nil
}

// flush writes the assistant message built so far to the mirror. Harness.mu is held.
func (t *turn) flush(h *Harness) {
	if len(t.blocks) == 0 {
		return
	}
	content := make([]map[string]any, 0, len(t.blocks))
	for _, b := range t.blocks {
		switch b.kind {
		case "text":
			content = append(content, map[string]any{"type": "text", "text": b.text})
		case "thinking":
			content = append(content, map[string]any{"type": "thinking", "thinking": b.text})
		default:
			content = append(content, b.call)
		}
	}
	t.blocks = nil
	if err := t.write(h, map[string]any{"role": "assistant", "content": content, "detached": t.detached}); err != nil && t.err == nil {
		t.err = err
	}
}

var scheduleTitles = map[string]bool{"Run schedule": true, "Running schedule": true}

// stripSummary removes the toolSummary agy adds to MCP call arguments, at any depth (T3 Protocol:419-465, quirk 11).
func stripSummary(v any) any {
	switch v := v.(type) {
	case map[string]any:
		delete(v, "toolSummary")
		for k, e := range v {
			v[k] = stripSummary(e)
		}
	case []any:
		for i, e := range v {
			v[i] = stripSummary(e)
		}
	}
	return v
}
