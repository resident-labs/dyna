package agy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/sessiondb"
)

// T3 ends a prompt that agy leaves open without updates after 15 minutes, the clock suspended while a tool call or an approval
// is open, and holds a settled turn for a background command at most 30 minutes (Adapter:259-264,311-313, quirks 1 and 31). They
// are fields of the Harness so tests can shorten them.
const (
	defaultPromptInactivity = 15 * time.Minute
	defaultHoldMax          = 30 * time.Minute
	defaultWatchEvery       = 10 * time.Second
)

var errInactive = errors.New("agy sent no update for too long; the turn was ended")

// block is one part of the assistant message being built.
type block struct {
	kind     string // "text", "thinking" or "toolCall"
	text     string
	call     map[string]any
	replyEnd bool // usage_update or prompt completion, not merely a thought between text blocks
}

type call struct {
	name     string
	closed   bool
	failed   bool
	execute  bool
	outlives bool // a command or schedule agy goes on running after its prompt ends (T3 AntigravityProtocol.ts:60-76)
}

// turn is what a turn's updates build up while it runs. Every field is guarded by Harness.mu.
type turn struct {
	readCtx    context.Context // Start through Abort/end of turn, including steers
	stopReads  context.CancelFunc
	id         contract.TurnID
	open       int // prompts sent and not answered
	log        *sessiondb.Log
	logEnded   bool
	closing    bool
	aborted    bool
	lastUpdate time.Time
	calls      map[string]*call
	idled      map[string]bool // launches the session's records no longer show at work; a finished call is not one of them (T3 idleReportedSubagents, adapter.ts:5277-5308)
	detached   bool            // what agy does on its own, with no turn: its mirror entries are marked, so Recover never takes them for a turn's answer (T3 runs them as a continuation run of their own, adapter.ts:10676-10756)
	resumed    bool            // T3's outcomeResumed: "continue" was sent once after a late 404 (adapter.ts:10244-10275)
	offered    *told           // what the turn's prompts have offered so far, so an overlapping steer does not repeat it (T3 appContextOffered, adapter.ts:10875-10899)
	seq        int             // the last prompt offer made, numbered; committed holds the offer each context key was last committed from, so a late response of an older prompt never overwrites a newer one (T3 appContextCommittedSequence, adapter.ts:10096-10125)
	committed  map[string]int
	recording  int // prompts being sent whose inputs are not in the mirror yet; what agy answers meanwhile waits in held, so the mirror reads the user input first
	held       []map[string]any
	openCalls  int
	outlive    int  // open calls that outlive the prompt
	answered   bool // agy has gone on from the prompt: a tool call or a thought came (a 404 after that is transient)
	reply      bool // agy streams a reply no prompt asked for; its usage_update ends it
	native     bool // the session's records show a wake or children at work
	settledAt  time.Time
	holdDone   bool
	blocks     []block
	kept, cur  string // answers of earlier steered inputs; text since the last tool call
	last       string // the latest text
	textClosed bool   // current text segment ended (thought, usage_update, or prompt finish)
	usage      contract.Usage
	fail       *failure
	stopped    bool
	err        error // the connection broke, or the turn went silent
	queued     chan struct{}
	queuedOnce sync.Once
	lastSteer  chan struct{} // closed after the last reserved steer has been written, not answered
	imageSeq   int
	imageBytes int // decoded bytes of sandbox images in flight
	images     int
	finished   chan struct{}
	idle       chan struct{} // closed once an aborted turn has no prompt open
	idleOnce   sync.Once
	wake       chan struct{}
	activity   func(contract.TurnID, contract.ActivityKind, string)
	toolFinish func(contract.TurnID, contract.ToolFinished)
}

// Start sends the inputs as one prompt, and runs held follow-ups after its response, until none are held. It then holds the
// turn while agy still runs a background command or streams a reply nobody asked for (T3's post-settle continuation,
// enablePostSettleContinuation and postSettleCommandHold, quirks 1 and 2), for 30 minutes at most.
func (h *Harness) Start(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	if len(inputs) == 0 {
		return contract.TurnEnded{Turn: id}, errors.New("a turn needs at least one input")
	}
	if err := h.Connect(ctx); err != nil {
		h.doneOnce.Do(func() { close(h.done) })
		return contract.TurnEnded{Turn: id}, err
	}
	h.mu.Lock()
	broken, bound := h.broken, h.gen != ""
	h.mu.Unlock()
	if !h.cfg.LegacyBox && !bound {
		return contract.TurnEnded{Turn: id}, errors.New("agy runtime requires a conversation binding before a prompt")
	}
	if broken {
		// The saved conversation fails every prompt (T3 Outcome:53-55, 231-241): T3 starts a fresh session, and so does this, from a
		// handoff still owed or the recovery notice.
		carried, gen := h.replacementHandoff()
		h.notice("agy's saved conversation can no longer be sent to the model; a new one is opened, and the transcript keeps the earlier one")
		if err := h.freshConversation(ctx, carried, gen); err != nil {
			return contract.TurnEnded{Turn: id}, err
		}
	}
	t := &turn{
		id: id, lastUpdate: time.Now(), calls: map[string]*call{}, idled: map[string]bool{}, queued: make(chan struct{}), finished: make(chan struct{}), idle: make(chan struct{}),
		wake: make(chan struct{}, 1), activity: func(contract.TurnID, contract.ActivityKind, string) {}, toolFinish: h.Finished,
	}
	t.readCtx, t.stopReads = context.WithCancel(ctx)
	defer t.stopReads()
	if h.Activity != nil {
		t.activity = h.Activity
	}
	h.mu.Lock()
	h.flushIdle()
	h.turn = t
	h.detached, h.quarantine = false, false
	t.open = 1
	h.mu.Unlock()
	defer close(t.finished)
	if err := h.begin(t, inputs, started, false); err != nil {
		return h.endTurn(t, err)
	}
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go h.watch(t, stopWatch)
	t.activity(id, contract.ActivityModelWait, "waiting for model")
	for {
		select {
		case <-t.wake:
		case <-ctx.Done():
			// A cancelled run still leaves agy running its prompt, so cancel it, as Abort does.
			h.cancel(context.Background(), t)
			res, _ := h.endTurn(t, nil)
			return res, ctx.Err()
		}
		h.mu.Lock()
		if t.open > 0 {
			h.mu.Unlock()
			continue
		}
		if f := t.fail; f != nil && f.resume && !t.resumed && !t.stopped && t.err == nil && !t.aborted {
			// A 404 after the model answered is a transient edge error: T3 reports a retry and sends "continue" once, in the same
			// turn, and a second failure ends it (adapter.ts:10242-10275). It goes as a short steer-style prompt, with no instructions.
			t.resumed, t.fail = true, nil
			t.kept, t.cur = acp.JoinReply(t.kept, t.cur), ""
			t.open++
			t.settledAt = time.Time{}
			h.mu.Unlock()
			h.notice("agy hit a transient error (" + f.message + "); sending \"continue\" once")
			if err := h.begin(t, []contract.TurnInput{{Text: "continue"}}, nil, true); err != nil {
				return h.endTurn(t, err)
			}
			continue
		}
		ended := t.fail != nil || t.stopped || t.err != nil || t.aborted
		if len(h.held) == 0 || ended {
			if !ended && t.settledAt.IsZero() {
				// First look after the response: agy's records may show work that outlives it.
				t.settledAt = time.Now()
				h.mu.Unlock()
				h.checkNative(t)
				t.signal()
				continue
			}
			if !ended && !t.holdDone && t.holding() {
				h.mu.Unlock()
				continue
			}
			t.closing = true
			h.mu.Unlock()
			return h.endTurn(t, nil)
		}
		next := h.held[0]
		h.held = h.held[1:]
		t.kept, t.cur = acp.JoinReply(t.kept, t.cur), ""
		t.open++
		t.settledAt = time.Time{}
		h.mu.Unlock()
		if err := h.begin(t, []contract.TurnInput{next}, nil, false); err != nil {
			return h.endTurn(t, err)
		}
	}
}

// holding is true while the settled turn waits for work agy goes on with. Harness.mu is held.
func (t *turn) holding() bool { return t.outlive > 0 || t.reply || t.native }

// closeReply distinguishes a model reply boundary from a paragraph or a
// chunk. A reply can end while a steer still has a prompt open.
func (t *turn) closeReply() {
	t.textClosed = true
	if n := len(t.blocks); n > 0 {
		t.blocks[n-1].replyEnd = true
	}
}

// endTurn builds the result and ends the turn: the queue is dropped, as a finished run takes no input.
func (h *Harness) endTurn(t *turn, err error) (contract.TurnEnded, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t.closing = true
	// After a forced cancel, Kill can join the process before the pending
	// prompt's reader observes EOF. Publish the loss before returning.
	if t.aborted && t.open > 0 && !h.cfg.LegacyBox {
		h.lost.Store(true)
	}
	h.turn, h.held = nil, nil
	// Work agy still runs is left to run: a later message does not cancel it, Stop does (T3 Adapter:265-269, quirk 3).
	h.detached = !t.aborted && t.holding()
	if err == nil {
		err = t.err
	}
	// The mirror flushes at each tool call. Only the closing assistant replies
	// still here can be schema candidates; never parse the combined Final.
	var closing []string
	if h.cfg.CollectClosingTexts && !t.aborted && !t.stopped && err == nil && (t.fail == nil || t.fail.cause == contract.CauseOutputLimit) {
		var text string
		for i, b := range t.blocks {
			switch b.kind {
			case "text":
				text = acp.JoinReply(text, b.text)
			case "toolCall":
				closing, text = nil, ""
			}
			// A later block after a reply boundary proves the earlier reply
			// finished. The final one needs a successful stop reason too:
			// even max_tokens may have sent a trailing usage_update.
			if b.replyEnd && text != "" && (i+1 < len(t.blocks) || t.fail == nil) {
				closing = append(closing, text)
				text = ""
			}
		}
	}
	t.flush(h)
	h.blocked = err == nil && t.fail != nil && t.fail.blocks
	// A turn that did not finish leaves its ending in the mirror, so Recover never takes the text before it for a finished answer
	// (a retry wake reuses the delivery ids, and the engine's failed turn must be continued with a new prompt, not reported done).
	switch {
	case t.aborted || (err == nil && t.fail == nil && t.stopped):
		h.recordEnding("aborted", "")
	case err != nil:
		h.recordEnding("error", err.Error())
	case t.fail != nil:
		h.recordEnding("error", t.fail.message)
	}
	res := contract.TurnEnded{Turn: t.id, Outcome: contract.TurnCompleted, Final: acp.JoinReply(t.kept, t.cur), LastText: t.last, ClosingTexts: closing, Usage: t.usage}
	res.Usage.Model = h.cfg.Model.ID
	switch {
	case t.aborted:
		res.Outcome, res.Final = contract.TurnStopped, ""
		return res, nil
	case err != nil:
		return res, err
	case t.fail != nil:
		res.AgyModelQuotaUntil = t.fail.quotaUntil
		res.Outcome, res.Error, res.Cause, res.ModelRetryAfterSeconds = contract.TurnFailed, t.fail.message, t.fail.cause, t.fail.retryAfter
		return res, nil
	case t.stopped:
		res.Outcome, res.Final = contract.TurnStopped, ""
	}
	return res, nil
}

// checkNative asks agy's records whether a wake is queued or native children still work (T3 hasPendingReply and
// subagentsOutlivingPrompt, AntigravityAdapterV2.ts:321-348). It runs unlocked: it reads files.
func (h *Harness) checkNative(t *turn) {
	// A launch that completed may still have children at work: every call that did not fail counts until the records show its
	// children idle (T3 reads the running subagents, not the open tool calls, adapter.ts:5277-5308).
	h.mu.Lock()
	sid := h.sessionID
	var launches []string
	for id, c := range t.calls {
		if !c.failed && !t.idled[id] {
			launches = append(launches, id)
		}
	}
	h.mu.Unlock()
	atWork := sessiondb.ChildrenAtWork(h.cfg.GeminiDir, sid, launches)
	pending := sessiondb.PendingReply(h.cfg.GeminiDir, sid)
	native := pending || len(atWork) > 0
	h.mu.Lock()
	for _, id := range launches {
		if !slices.Contains(atWork, id) {
			t.idled[id] = true
		}
	}
	changed := t.native != native
	t.native = native
	h.mu.Unlock()
	if changed {
		t.signal()
	}
}
func (h *Harness) noteBroken(f *failure) {
	if f != nil && f.broken {
		h.broken = true
	}
}

// watch ends a turn agy has left silent, a turn stuck open after a session-log
// error step or failed steered prompt, and a settled turn held too long
// (quirks 1 and 31). Silence does not count while a tool call is open
// (T3 Base:3233-3269, 10764-10774).
func (h *Harness) watch(t *turn, stop <-chan struct{}) {
	ticker := time.NewTicker(h.watchEvery)
	defer ticker.Stop()
	var seenLog *sessiondb.Log
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		h.mu.Lock()
		quiet := t.open > 0 && t.openCalls == 0 && time.Since(t.lastUpdate) >= h.watchEvery
		silent := t.open > 0 && t.openCalls == 0 && time.Since(t.lastUpdate) > h.promptInactivity
		settled := t.open == 0 && !t.settledAt.IsZero()
		if settled && time.Since(t.settledAt) > h.holdMax {
			t.holdDone = true
		}
		p := h.p
		log := t.log
		alreadyEnded := t.aborted || t.stopped || t.closing
		orphanedFail := quiet && !alreadyEnded && (t.fail != nil || t.err != nil)
		if orphanedFail {
			if t.fail != nil {
				t.fail.resume = false
			}
			t.logEnded = true
			h.restart = true
		}
		checkLog := quiet && !alreadyEnded && t.fail == nil && t.err == nil && log != nil
		if !checkLog {
			seenLog = nil
		}
		if silent && t.err == nil {
			t.err = errInactive
		}
		h.mu.Unlock()
		if orphanedFail {
			p.client.Kill()
			return
		}
		if checkLog {
			step, _ := log.Check()
			if step == nil || !step.IsError {
				seenLog = nil
			} else if seenLog != log {
				// Require the error step to persist across one quiet watch tick
				// so a normal in-flight prompt response is never raced.
				seenLog = log
			} else {
				kill := false
				h.mu.Lock()
				if t.open > 0 && t.openCalls == 0 && !t.aborted && !t.stopped && !t.closing && t.fail == nil && t.err == nil && t.log == log && time.Since(t.lastUpdate) >= h.watchEvery {
					now := time.Now()
					if f := outcome("end_turn", step, now, t.answered); f != nil {
						if !step.Ambiguous && f.retryAfter > 0 {
							f.quotaUntil = modelQuotaUntil(step.Error, now)
						}
						f.resume = false
						t.fail = f
						t.logEnded = true
						h.restart = true
						h.noteBroken(t.fail)
						kill = true
					}
				}
				h.mu.Unlock()
				if kill {
					p.client.Kill()
					return
				}
			}
		}
		if settled {
			h.checkNative(t)
			t.signal()
		}
		if silent {
			p.client.Kill()
			return
		}
	}
}

// reserveSteer orders native images and user steers without holding Harness.mu
// over stdin. A later steer or cancel must not overtake an asynchronous write.
// Harness.mu is held. The caller closes written when done writing.
func (t *turn) reserveSteer() (previous, written chan struct{}) {
	t.open++
	previous, t.lastSteer = t.lastSteer, make(chan struct{})
	return previous, t.lastSteer
}

// Steer is a second prompt while the first runs: agy 1.5 and later steers the turn with it (T3 ACPS:77-85, adapter.ts:10229-10345).
func (h *Harness) Steer(_ context.Context, input contract.TurnInput) error {
	h.mu.Lock()
	t := h.turn
	if t == nil || t.closing || t.aborted {
		h.mu.Unlock()
		return harness.ErrNoTurn
	}
	previous, written := t.reserveSteer()
	if t.textClosed {
		t.kept, t.cur = acp.JoinReply(t.kept, t.cur), ""
	}
	h.mu.Unlock()
	if previous != nil {
		<-previous
	}
	defer close(written)
	return h.begin(t, []contract.TurnInput{input}, nil, true)
}

// FollowUp is held until the prompt answers, then sent as a prompt of its own: agy only steers.
func (h *Harness) FollowUp(_ context.Context, input contract.TurnInput) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn == nil || h.turn.closing {
		return harness.ErrNoTurn
	}
	h.held = append(h.held, input)
	return nil
}

// ClearQueue drops the held follow-ups.
func (h *Harness) ClearQueue(context.Context) error {
	h.mu.Lock()
	h.held = nil
	h.mu.Unlock()
	return nil
}

// Abort cancels the running turn.
func (h *Harness) Abort(ctx context.Context) error {
	h.mu.Lock()
	t := h.turn
	// Stop quarantines what agy does on its own until the next turn or process (T3 quarantineStoppedRun, adapter.ts:9484).
	h.quarantine = true
	h.mu.Unlock()
	if t != nil {
		return h.cancel(ctx, t)
	}
	// No turn is running: Stop still cancels whatever agy runs on its own, a command or a reply, which a new message never does.
	// T3 sends session/cancel whether or not a prompt is active, and returns when none is (Adapter:252-269, ARUN:2653-2657, quirk 3).
	// It is idempotent, and a no-op with no process.
	h.mu.Lock()
	p, sid := h.p, h.sessionID
	h.detached = false
	h.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.client.Notify("session/cancel", map[string]any{"sessionId": sid})
}

// cancel is T3's cancel (ARUN:2625-2688, cancelBehavior "wait-for-prompt"): agy drops a cancel that reaches it before its
// prompt, so wait until the prompt is written; send session/cancel; wait for the prompt's response; kill the process if
// it does not come. Each wait has its own CancelTimeout.
func (h *Harness) cancel(ctx context.Context, t *turn) error {
	h.mu.Lock()
	p, sid := h.p, h.sessionID
	t.aborted = true
	t.stopReads()
	written := t.lastSteer
	if written == nil {
		written = t.queued
	}
	t.settle()
	h.held = nil
	h.mu.Unlock()
	t.signal() // a turn held after its response ends now
	if p == nil {
		return nil
	}
	wait := time.NewTimer(h.cfg.CancelTimeout)
	select {
	case <-written:
	case <-t.finished:
		wait.Stop()
		return nil
	case <-wait.C:
		p.client.Kill() // a blocked write also blocks session/cancel
		return nil
	case <-ctx.Done():
		wait.Stop()
		return ctx.Err()
	}
	wait.Stop()
	if err := p.client.Notify("session/cancel", map[string]any{"sessionId": sid}); err != nil {
		p.client.Kill()
		return nil
	}
	wait = time.NewTimer(h.cfg.CancelTimeout)
	defer wait.Stop()
	select {
	case <-t.idle:
	case <-wait.C:
		p.client.Kill()
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// settle closes idle once an aborted turn has no prompt open. Harness.mu is held.
func (t *turn) settle() {
	if t.aborted && t.open == 0 {
		t.idleOnce.Do(func() { close(t.idle) })
	}
}

// signal wakes Start to look at the turn again.
func (t *turn) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}
