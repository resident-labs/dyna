package live

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Channel owns the transient box channel state. Its session lock guards its fields.
type Channel struct {
	stop             context.CancelFunc
	wake             chan struct{}
	asks             chan uint64
	agents           chan contract.BoxMessage
	agentReadyWake   chan struct{}
	computeWake      chan struct{}
	mcpRefresh       chan uint64
	computeCoreReady atomic.Bool
	codemode         atomic.Pointer[contract.CodemodeSupport]
	asked            uint64
	answers          map[uint64]chan contract.BoxReading
	shellWatching    uint64
	// The compaction asked of this box before a quiet stop: the last turn it was asked after, whether the box loop still has
	// to send it, and until when a stop waits for the answer.
	compactTurn  contract.TurnID
	compactSend  bool
	compactUntil time.Time
	// A stop asked while no turn runs, which the box loop still has to send.
	stopSend bool
}

// Lock is transitional while channel coordination and terminal state remain in engine.
// It returns false for a removed session without retaining the lock.
func (s *Session) Lock() bool {
	s.mu.Lock()
	if s.removed {
		s.mu.Unlock()
		return false
	}
	return true
}

// Unlock releases the transitional session lock.
func (s *Session) Unlock() { s.mu.Unlock() }

// Connected reports whether a live handle has a box channel.
func (s *Session) Connected() (connected, open bool) {
	if !s.Lock() {
		return false, false
	}
	defer s.Unlock()
	return s.channel != nil, true
}

// Stale reports whether the connected box should restart: its box agent is older than the engine, or something marked it.
func (s *Session) Stale() bool {
	if !s.Lock() {
		return false
	}
	defer s.Unlock()
	return s.channel != nil && (s.stale || s.refresh != "")
}

// SetStale records what the connecting box agent reported. Each connection sets it anew. The caller holds the session lock.
func (s *Session) SetStale(stale bool) { s.stale = stale }

// Refresh returns the mark asking this box to restart, empty if there is none.
func (s *Session) Refresh() string {
	if !s.Lock() {
		return ""
	}
	defer s.Unlock()
	return s.refresh
}

// MarkRefresh asks this box to restart, and with wake to come straight back once it stops, which a box that is asleep does not
// need. A box does not report a mark, so unlike the stale flag it outlasts a reconnect, and the first one stands, so a repeat sends
// no second notice. The caller holds the session lock.
func (s *Session) MarkRefresh(mark string, wake bool) {
	if s.refresh == "" {
		s.refresh = mark
	}
	s.refreshWake = s.refreshWake || wake
}

// RefreshWake returns the mark of a box that is to come straight back, empty if it is not.
func (s *Session) RefreshWake() string {
	if !s.Lock() {
		return ""
	}
	defer s.Unlock()
	if !s.refreshWake {
		return ""
	}
	return s.refresh
}

// ClearRefresh says a new box agent has started, which is what a mark asked for. The caller holds the session lock.
func (s *Session) ClearRefresh() { s.refresh, s.refreshWake = "", false }

// Channel returns the attached channel. The caller holds the session lock.
func (s *Session) Channel() *Channel { return s.channel }

// SetChannel replaces the channel. The caller holds the session lock.
func (s *Session) SetChannel(channel *Channel) {
	s.channel = channel
	s.notifyWorkspaceChange()
}

// WaitForWorkspace returns nil when ready. With the session locked, capture
// this signal before waiting so a reconnect cannot slip past a queued agent.
func (s *Session) WaitForWorkspace() <-chan struct{} {
	if s.channel.ComputeCoreReady() {
		return nil
	}
	if s.workspaceChange == nil {
		s.workspaceChange = make(chan struct{})
	}
	return s.workspaceChange
}

func (s *Session) notifyWorkspaceChange() {
	if s.workspaceChange != nil {
		close(s.workspaceChange)
		s.workspaceChange = nil
	}
}

// RecoverWorkspace accepts only the probe of the still-attached channel.
func (s *Session) RecoverWorkspace(channel *Channel) {
	if s.channel != channel {
		return
	}
	channel.SetComputeCoreReady(true)
	s.notifyWorkspaceChange()
	channel.Wake()
}

// NewChannel makes a box channel. The caller holds its session lock.
func NewChannel(stop context.CancelFunc) *Channel {
	return &Channel{stop: stop, wake: make(chan struct{}, 1), asks: make(chan uint64, 8), agents: make(chan contract.BoxMessage, 16),
		agentReadyWake: make(chan struct{}, 1), computeWake: make(chan struct{}, 1), mcpRefresh: make(chan uint64, 1), answers: make(map[uint64]chan contract.BoxReading)}
}

// Wake notifies a box loop. The caller holds the session lock.
func (c *Channel) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Close stops a detached channel under the session lock. It accepts a nil channel.
func (c *Channel) Close() {
	if c != nil {
		c.stop()
	}
}

func (c *Channel) WakeSignal() <-chan struct{} { return c.wake }
func (c *Channel) Asks() <-chan uint64         { return c.asks }

// Agents hands the box loop the agent messages to send, in order.
func (c *Channel) Agents() <-chan contract.BoxMessage { return c.agents }

// SendAgent queues an agent message for the box and reports whether the queue took it. A full queue means the box stopped reading.
func (c *Channel) SendAgent(body contract.BoxMessageBody) bool {
	select {
	case c.agents <- contract.BoxMessage{Body: body}:
		return true
	default:
		return false
	}
}

// WakeAgentReady asks the box pump to read the current set of remote agents
// accepting controls. A single wake covers all changes before the pump reads it.
func (c *Channel) WakeAgentReady() {
	select {
	case c.agentReadyWake <- struct{}{}:
	default:
	}
}

func (c *Channel) AgentReadyWake() <-chan struct{} { return c.agentReadyWake }

// WakeCompute tells the box loop that compute calls wait to go out. The engine's queue holds them, so a wake never drops one.
func (c *Channel) WakeCompute() {
	select {
	case c.computeWake <- struct{}{}:
	default:
	}
}

// ComputeWake is where the box loop hears that compute calls wait to go out.
func (c *Channel) ComputeWake() <-chan struct{} { return c.computeWake }

// NotifyMCPRefresh coalesces an add-on bundle sync notice for the box's MCP catalog.
func (c *Channel) NotifyMCPRefresh(version uint64) {
	select {
	case <-c.mcpRefresh:
	default:
	}
	select {
	case c.mcpRefresh <- version:
	default:
	}
}

// MCPRefresh delivers coalesced add-on refresh versions to the box channel pump.
func (c *Channel) MCPRefresh() <-chan uint64 { return c.mcpRefresh }

// SetComputeCoreReady records whether the connected compute box positively reported core-tools prerequisites
// (usable dyna CLI, gh, and callsocket termination semantics) on this channel.
func (c *Channel) SetComputeCoreReady(ready bool) { c.computeCoreReady.Store(ready) }

// SetCodemode records whose exec calls the connected box can run. A new channel starts with none.
func (c *Channel) SetCodemode(can contract.CodemodeSupport) { c.codemode.Store(&can) }

// Codemode reports what the connected box said it can run.
func (c *Channel) Codemode() (can contract.CodemodeSupport) {
	if c == nil || c.codemode.Load() == nil {
		return can
	}
	return *c.codemode.Load()
}

// ComputeCoreReady reports whether the connected compute box positively verified core-tools readiness.
func (c *Channel) ComputeCoreReady() bool { return c != nil && c.computeCoreReady.Load() }

// AskStats queues a question for the box and returns where its answer arrives. A full queue means the box stopped
// reading, so nothing arrives and the wait runs out. The caller holds the session lock, and later calls ForgetStats.
func (c *Channel) AskStats() (uint64, <-chan contract.BoxReading) {
	c.asked++
	answer := make(chan contract.BoxReading, 1)
	select {
	case c.asks <- c.asked:
		c.answers[c.asked] = answer
	default:
	}
	return c.asked, answer
}

// AnswerStats gives an answer to its question. The caller holds the session lock.
func (c *Channel) AnswerStats(ask uint64, reading contract.BoxReading) {
	if answer, ok := c.answers[ask]; ok {
		delete(c.answers, ask)
		answer <- reading
	}
}

// ForgetStats drops a question nobody waits for any more. The caller holds the session lock.
func (c *Channel) ForgetStats(ask uint64) { delete(c.answers, ask) }

// ShellWatchChanged sets the last requested shell watch generation and reports whether it changed.
func (c *Channel) ShellWatchChanged(shell uint64) bool {
	changed := c.shellWatching != shell
	c.shellWatching = shell
	return changed
}

// AskCompact asks the box loop to send a compaction once per turn, and reports whether the answer is still awaited at now.
// The caller holds the session lock.
func (c *Channel) AskCompact(turn contract.TurnID, until, now time.Time) bool {
	if c.compactTurn != turn {
		c.compactTurn, c.compactSend, c.compactUntil = turn, true, until
		c.Wake()
	}
	return now.Before(c.compactUntil)
}

// TakeCompact returns a compaction waiting to be sent. The caller holds the session lock.
func (c *Channel) TakeCompact() (contract.TurnID, bool) {
	send := c.compactSend
	c.compactSend = false
	return c.compactTurn, send
}

// CompactAnswered ends the wait for a compaction. The caller holds the session lock.
func (c *Channel) CompactAnswered() { c.compactUntil = time.Time{} }

// AskStop asks the box loop to send a stop that names no turn: the box passes it to a harness that can still be running work
// after its turn ended. The caller holds the session lock.
func (c *Channel) AskStop() {
	c.stopSend = true
	c.Wake()
}

// TakeStop returns a stop waiting to be sent. The caller holds the session lock.
func (c *Channel) TakeStop() bool {
	send := c.stopSend
	c.stopSend = false
	return send
}
