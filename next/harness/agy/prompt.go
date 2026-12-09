package agy

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy/handoff"
	"github.com/resident-labs/dyna/harness/agy/sessiondb"
)

// slashCommand is T3's test for a message that opens a native command (ContextHandoffDelivery.ts SLASH_COMMAND): a first word with a second slash is a path.
var slashCommand = regexp.MustCompile(`^\s*/[^\s/]+(?:\s|$)`)

// askOwnerLine tells agy what to do instead of asking the user in its own way: Dyna answers agy's native questions and forms as cancelled
// (T3 shows them to the user; Dyna has nobody to ask).
const askOwnerLine = "You cannot ask the owner questions through Antigravity's own question prompts or forms; they are cancelled. To ask the owner something, use Dyna's question tool."

// helpLine is there because agy does not show its model the tools' field descriptions: each dyna tool lists its actions and fields in its help action.
const helpLine = "Before first using a dyna tool, call its `help` action: it lists the actions and each field."

// sandboxLine tells agy that its built-in local and orchestration tools are disabled and gives the exact sandbox MCP parameter shapes.
const sandboxLine = "Antigravity's built-in local and orchestration tools (`read_file`, `write_file`, `edit_file`, `run_command`, `manage_task`, `schedule`, `update_steps`, subagents, `swarm`, `run_workflow`) are disabled; only `search_web` and the configured MCP servers work.\n" +
	"Use `call_mcp_tool` with `ServerName: \"sandbox\"` for files and shell (including MCP schema files and `.system_generated` output files — use `sandbox` `read`, not `read_file`):\n" +
	"- `read`: `{path, offset?, limit?}` | `write`: `{path, content}` | `edit`: `{path, edits: [{oldText, newText}]}`\n" +
	"- `bash`: `{command, cwd?, host?, description?, timeout?}` | `job`: `{action: \"output\"|\"stop\"|\"list\", job?}` (`job` required for `output`/`stop`)"

// told is what agy has been told in prompts since its process started or its conversation was compacted (T3 adapter.ts
// promptInstructionStates, promptRuntimeInstructions, deliveredAppContext, compactionMarkers). gen changes on a reset, so a
// prompt that was written before it does not mark what it carried as told.
type told struct {
	gen          int
	instructions bool
	context      map[string]string
	runtime      string
}

// promptBlocks builds the blocks of a prompt as T3's resolvePromptParts does (adapter.ts:9980-10075): context entries that
// changed as <external_KEY> blocks before the prompt; the user text, wrapped with the instructions the first time; the
// attachments; and the runtime info after, when its text changed. A native slash command is sent as it is, with nothing
// around it. A steer carries only the changed context entries, its text and attachments, with no instructions and no runtime
// info (adapter.ts:10875-10899), and counts what the turn's earlier prompts offered as seen, so overlapping prompts do not
// repeat it. It returns what to mark as told once the prompt has been answered (adapter.ts:10185-10225).
func (h *Harness) promptBlocks(t *turn, inputs []contract.TurnInput, p *process, steer bool) (blocks []map[string]any, commit func(bool), carried bool, err error) {
	// The attachments are read first, so that nothing is offered until the prompt can be built.
	var attachments []map[string]any
	var total int64
	for _, input := range inputs {
		attached, err := attachmentBlocks(input.Files, p, &total)
		if err != nil {
			return nil, nil, false, err
		}
		attachments = append(attachments, attached...)
	}
	slash := slashCommand.MatchString(inputs[0].Text)
	// What the prompt offers is read, built and recorded as offered in one scope, so a prompt built meanwhile sees it and neither
	// overwrites the other's state (T3 does this in one step of the turn's run, adapter.ts:10867-10899).
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.told
	offeredBefore := t.offered
	if offeredBefore != nil && offeredBefore.gen == state.gen {
		state = *offeredBefore
	}
	next := told{gen: state.gen, instructions: state.instructions, context: map[string]string{}, runtime: state.runtime}
	for k, v := range state.context {
		next.context[k] = v
	}
	sent := map[string]string{}
	if !slash {
		for _, s := range h.current() {
			if state.context[string(s.Key)] != s.Text {
				blocks = append(blocks, map[string]any{"type": "text", "text": "<external_" + string(s.Key) + ">" + s.Text + "</external_" + string(s.Key) + ">"})
				next.context[string(s.Key)] = s.Text
				sent[string(s.Key)] = s.Text
			}
		}
	}
	instructions := ""
	if !slash && !steer && !state.instructions {
		parts := slices.DeleteFunc(append([]string{h.cfg.Instructions}, h.cfg.ProjectInstructions...), func(s string) bool { return s == "" })
		parts = append(parts, askOwnerLine, helpLine, sandboxLine)
		instructions = "<dyna_instructions>\n" + strings.Join(parts, "\n\n") + "\n</dyna_instructions>"
		next.instructions = true
	}
	for i, input := range inputs {
		text := input.Text
		if i == 0 && !slash && !steer && (h.handoff != "" && h.hstatus == handoffPending || h.fbText != "" && h.fbStatus == handoffPending) {
			// T3 puts the history ahead of the user's text in the same message (ContextHandoffDelivery.ts withInlineContext); a slash command is
			// not given it, as T3 defers the context to the turn after (isSlashCommandMessage).
			if h.handoff != "" && h.hstatus == handoffPending {
				text, h.hstatus, h.carryKind = handoff.Prompt(h.handoff, text), handoffSending, "engine"
			} else {
				text, h.fbStatus, h.carryKind = handoff.Prompt(h.fbText, text), handoffSending, "fallback"
			}
			carried = true
		}
		if i == 0 && instructions != "" {
			text = instructions + "\n\n<user_request>\n" + text + "\n</user_request>"
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	blocks = append(blocks, attachments...)
	if !slash && !steer {
		model := h.cfg.Model
		info := "<runtime_info>In case you're asked: you are running in Dyna through the agy harness, as " + model.ID
		if model.Thinking != "" {
			info += " with " + string(model.Thinking) + " reasoning effort"
		}
		info += ". No need to mention this otherwise.</runtime_info>"
		if info != state.runtime {
			blocks = append(blocks, map[string]any{"type": "text", "text": info})
			next.runtime = info
		}
	}
	t.offered = &next
	t.seq++
	seq := t.seq
	// commit runs with Harness.mu held, in the same scope that settles the prompt, before anything wakes the turn.
	commit = func(failed bool) {
		if h.told.gen != next.gen {
			return
		}
		// A prompt that ended in an error leaves the context entries unsent, so the next prompt carries them; the instructions
		// are kept told (T3 adapter.ts:10185-10225, rollbackOfferedAppContext, which only undoes the turn's latest offer).
		if failed {
			if t.offered == &next {
				t.offered = offeredBefore
			}
		} else {
			if h.told.context == nil {
				h.told.context = map[string]string{}
			}
			if t.committed == nil {
				t.committed = map[string]int{}
			}
			for k, v := range sent {
				if t.committed[k] < seq {
					t.committed[k] = seq
					h.told.context[k] = v
				}
			}
		}
		h.told.instructions = h.told.instructions || next.instructions
		if next.runtime != "" {
			h.told.runtime = next.runtime
		}
	}
	return blocks, commit, carried, nil
}

// resetTold makes the next prompt carry everything again: agy's process restarted, or its conversation was compacted or is new
// (T3 adapter.ts compactionMarkers). Harness.mu is held.
func (h *Harness) resetTold() {
	h.told = told{gen: h.told.gen + 1}
}

// flushIdle writes what agy did with no turn running to the mirror and forgets it. Harness.mu is held.
func (h *Harness) flushIdle() {
	if h.idle != nil {
		h.idle.flush(h)
		h.idle = nil
	}
}

// begin sends one prompt and, once agy has it, writes the inputs to the mirror and tells the caller. t.open already counts it.
func (h *Harness) begin(t *turn, inputs []contract.TurnInput, started func(), steer bool) error {
	h.mu.Lock()
	p, sid := h.p, h.sessionID
	h.mu.Unlock()
	blocks, commit, carried, err := h.promptBlocks(t, inputs, p, steer)
	if err != nil {
		h.mu.Lock()
		t.open--
		t.settle()
		h.mu.Unlock()
		t.signal()
		return err
	}
	if carried {
		// The history is marked as being sent before the wire write, so a crash after it is told from one before it (T3 persists the
		// delivery as pending around the injection, ContextHandoffDelivery.ts). A mark that cannot be saved stops the send.
		if err := h.writeState(); err != nil {
			h.mu.Lock()
			if h.carryKind == "fallback" {
				h.fbStatus = handoffPending
			} else {
				h.hstatus = handoffPending
			}
			h.carryKind = ""
			t.open--
			t.settle()
			h.mu.Unlock()
			t.signal()
			return err
		}
	}
	h.mu.Lock()
	t.recording++
	h.mu.Unlock()
	// The log is read before the prompt so that only the steps it adds are looked at.
	log, warning := sessiondb.Open(h.cfg.GeminiDir, sid)
	if warning != "" {
		h.notice(warning)
	}
	pending, err := p.client.Start("session/prompt", map[string]any{"sessionId": sid, "prompt": blocks})
	if err != nil {
		h.recorded(t)
		if carried {
			h.handoffResult(err)
		}
		h.mu.Lock()
		t.open--
		t.settle()
		h.mu.Unlock()
		t.signal()
		return h.exitError("session/prompt", err, p)
	}
	// agy has the prompt now. A mirror that cannot be written fails the turn when the prompt ends, but does not leave it running unseen.
	if err := h.recordInputs(inputs); err != nil {
		h.mu.Lock()
		t.err = errors.Join(t.err, err)
		h.mu.Unlock()
	}
	h.recorded(t)
	t.queuedOnce.Do(func() { close(t.queued) })
	if started != nil {
		started()
	}
	go func() {
		var raw struct {
			StopReason string `json:"stopReason"`
			Usage      struct {
				InputTokens       int64 `json:"inputTokens"`
				OutputTokens      int64 `json:"outputTokens"`
				CachedReadTokens  int64 `json:"cachedReadTokens"`
				CachedWriteTokens int64 `json:"cachedWriteTokens"`
			} `json:"usage"`
		}
		err := pending.Wait(context.Background(), &raw)
		if carried {
			h.handoffResult(err)
		}
		// Unlocked: the log is read from disk.
		var step *sessiondb.Step
		if err == nil && log != nil {
			var warning string
			if step, warning = log.Check(); warning != "" {
				h.notice(warning)
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		t.finishPrompt(h, p, raw.StopReason, step, raw.Usage.InputTokens, raw.Usage.OutputTokens, raw.Usage.CachedReadTokens, raw.Usage.CachedWriteTokens, err)
		// T3 marks the prompt's contents as told unless it was cancelled, refused or failed (adapter.ts:10185-10192). This happens
		// before the turn is woken, so what it reads of the failure is settled (adapter.ts:10867-10899).
		if err == nil && raw.StopReason != "cancelled" && raw.StopReason != "refusal" {
			commit(t.fail != nil)
		}
		t.signal()
	}()
	return nil
}

// finishPrompt takes a prompt's response. Harness.mu is held, and the caller wakes the turn once it has settled the rest.
func (t *turn) finishPrompt(h *Harness, p *process, reason string, step *sessiondb.Step, in, out, cachedRead, cachedWrite int64, err error) {
	t.open--
	if t.open == 0 {
		t.textClosed = true
	}
	t.settle()
	if err != nil {
		if t.aborted || t.err != nil {
			return
		}
		// T3 reads no failure out of an RPC error's text and shows none of agy's own (provider-core failure.ts).
		t.err = h.exitError("session/prompt", err, p)
		return
	}
	t.usage.InputTokens += in + cachedRead
	t.usage.OutputTokens += out
	t.usage.CacheReadTokens += cachedRead
	t.usage.CacheWriteTokens += cachedWrite
	h.context = in + cachedRead
	if reason == "cancelled" {
		t.stopped = true
		return
	}
	if step != nil && step.ReachedModel {
		t.answered = true
	}
	if t.fail == nil {
		if t.fail = outcome(reason, step, time.Now(), t.answered); t.fail != nil {
			// A second late 404 is an ordinary failure. Any failure read from the session log, but the one answered with "continue",
			// has the process restarted before the next turn (adapter.ts:10244, 10280).
			t.fail.resume = t.fail.resume && !t.resumed
			h.restart = h.restart || !t.fail.resume
		} else {
			t.fail = stopFailure(reason)
		}
		h.noteBroken(t.fail)
	}
}
