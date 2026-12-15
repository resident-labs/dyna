package vibe

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/handoff"
)

var _ harness.Harness = (*Harness)(nil)

type Harness struct {
	cfg       Config
	adapter   acp.Adapter
	mirror    string
	delivered acp.Deliveries
	lifecycle sync.Mutex // serialize Connect and Close, never taken on the read goroutine
	p         *acp.Process
	session   string
	stopErr   error
	closed    bool
	done      chan struct{}
	lost      atomic.Bool

	mu             sync.Mutex
	bound, sent    bool
	carried        string
	sections       []contract.ContextSection
	baseline       map[string]string
	lastCompaction string
	tools          acp.LoadedTools
	toolMode       contract.ToolMode
	turn           *turn
}

func (h *Harness) currentToolMode() contract.ToolMode {
	if h.cfg.CoreTools {
		return contract.ToolModeCore
	}
	return contract.ToolModeLegacy
}

func (h *Harness) StateLost() bool { return h.lost.Load() }

func (h *Harness) Done() <-chan struct{} { return h.done }

func (h *Harness) Close() error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if !h.closed {
		h.closed = true
		if h.stopErr == nil {
			close(h.done)
		}
		if h.p != nil {
			h.stopErr = h.p.Close()
		}
	}
	return h.stopErr
}

func (h *Harness) CanPark() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turn == nil && h.sent && !h.StateLost()
}

func (h *Harness) SessionFile() string { return h.mirror }

func (h *Harness) Delivered(_ context.Context, id contract.DeliverySeq) (bool, error) {
	return h.delivered.Contains(h.mirror, id)
}

func (h *Harness) Recover(id contract.TurnID, inputs []contract.TurnInput) (contract.TurnEnded, bool, error) {
	return acp.Recover(h.mirror, id, inputs)
}

func (h *Harness) Continue(ctx context.Context, id contract.TurnID, started func()) (contract.TurnEnded, error) {
	return h.Start(ctx, id, []contract.TurnInput{{Text: handoff.Continue}}, started)
}

func (h *Harness) Generation() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.bound {
		return h.cfg.Generation
	}
	return ""
}

func (h *Harness) Bind(_ context.Context, binding contract.ConversationStart) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if binding.Generation != h.cfg.Generation {
		return errors.New("Vibe generation mismatch")
	}
	if !h.bound {
		h.carried = handoff.Carried(binding)
		h.bound = true
	}
	return nil
}

// RecordToolHelp only sees Dyna's direct help calls. Native search and its
// history belong to Vibe and aren't exposed as verified MCP lookups.
func (h *Harness) RecordToolHelp(server, tool string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn != nil && h.turn.current != nil {
		h.tools = h.tools.Remember(server, tool)
	}
}

func (h *Harness) SetPromptSections(_ context.Context, sections []contract.ContextSection) error {
	h.sections = sections
	return nil
}

func (h *Harness) TransferModel(_ context.Context, _ contract.TurnID, model contract.ModelChoice, _ int, instructions string) (harness.ModelTransfer, error) {
	if model != h.cfg.Model {
		return harness.ModelTransfer{}, harness.ErrRefused
	}
	h.cfg.ModelInstructions = instructions
	return harness.ModelTransfer{Path: "unchanged"}, nil
}

// The CLI manages compaction. Never send slash commands for maintenance.
func (h *Harness) Compact(context.Context, int64) (harness.Compaction, error) {
	return harness.Compaction{}, nil
}
func (h *Harness) NewConversation(context.Context) error {
	// A /clear must have retired the old generation before this worker opened.
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sent {
		return harness.ErrRefused
	}
	h.carried = ""
	return nil
}

func (h *Harness) Abort(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn != nil {
		h.turn.cancel()
	}
	return nil
}

// Vibe does not negotiate concurrent prompts. Steers and follow-ups run in
// order after the current prompt, or stay unread if it fails or is stopped.
func (h *Harness) Steer(_ context.Context, input contract.TurnInput) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn == nil {
		return harness.ErrNoTurn
	}
	h.turn.queue = append(h.turn.queue, input)
	return nil
}

func (h *Harness) FollowUp(ctx context.Context, input contract.TurnInput) error {
	return h.Steer(ctx, input)
}

func (h *Harness) ClearQueue(context.Context) error { return nil } // owned by the turn

func (h *Harness) record(msg map[string]any) error {
	return h.appendEntry(map[string]any{"type": "message", "message": msg})
}

func (h *Harness) appendEntry(entry map[string]any) error {
	file, err := os.OpenFile(h.mirror, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	entry["id"] = rand.Text()
	entry["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	err = json.NewEncoder(file).Encode(entry)
	return errors.Join(err, file.Close())
}
