package pig

import (
	"context"
	"slices"
	"sync"

	"github.com/MichaelKinsy/PiG/agent"
)

// ReadBatch ties a harness's MCP reads to their assistant message. PiG sends
// the call ID over MCP, but not the other calls in the message.
type ReadBatch struct {
	mu      sync.Mutex
	reads   []string
	pending int
	done    chan struct{}
}

// PiG emits every start synchronously before launching a parallel batch, and
// an end even for a refused call. In sequential mode only one call is live.
func (b *ReadBatch) observe(_ context.Context, event agent.AgentEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch e := event.(type) {
	case agent.TurnStartEvent: // one model request, not the whole Dyna turn
		b.reads, b.pending, b.done = nil, 0, nil
	case agent.ToolExecutionStartEvent:
		if e.ParentToolCallID != "" {
			break
		}
		if e.ToolName == "read" {
			b.reads = append(b.reads, e.ToolCallID)
		} else {
			b.pending++
		}
	case agent.ToolExecutionEndEvent:
		if e.ParentToolCallID != "" || e.ToolName == "read" {
			break
		}
		b.pending--
		if b.pending == 0 && b.done != nil {
			close(b.done)
			b.done = nil
		}
	}
	return nil
}

// Siblings returns nil unless the read has outstanding non-read siblings.
// Otherwise the channel closes when the last of those calls ends.
func (b *ReadBatch) Siblings(call string) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending == 0 || !slices.Contains(b.reads, call) {
		return nil
	}
	if b.done == nil {
		b.done = make(chan struct{})
	}
	return b.done
}
