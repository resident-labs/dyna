package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// compactLimit bounds a compaction before a quiet stop, as Pi bounds the one in a model transfer.
const compactLimit = 10 * time.Minute

var (
	errTurnSettling = errors.New("turn is settling")
	errStopped      = errors.New("stopped before Pi took the turn")
)

type turnSink interface {
	DeliveryDone(context.Context, contract.TurnID, contract.DeliverySeq) error
	TurnOutput(context.Context, contract.TurnEnded) error
	Compacted(context.Context, contract.BoxCompactedRequest) error
	HandoffResult(context.Context, contract.HandoffResultRequest) error
}

// conversations is a harness that opens the native conversation the engine binds a turn to (contract.ConversationStart).
type conversations interface {
	// Generation is the engine generation of the conversation the harness has now, "" before any.
	Generation() string
	// Bind makes the generation's conversation the one the next prompt goes to, recorded before anything relies on it. A new generation
	// is a fresh conversation that starts from the binding's recovery and summary; the same one again changes nothing.
	Bind(context.Context, contract.ConversationStart) error
}

// turnSetup either refuses the turn outright or supplies work for its cancellable preparation.
type turnSetup interface {
	setupTurn(contract.TurnID) (func(context.Context) error, error)
}

// handoffSummaries is a harness that can summarize its conversation for the one after it with no tools.
type handoffSummaries interface {
	// HandoffSummary is the summary, "" when there is none to give. It asks the model at most once per request, even across a restart.
	HandoffSummary(context.Context, contract.HandoffAsk) (string, error)
}

// Runner forwards inputs to Pi without maintaining a second input queue.
type Runner struct {
	Harness harness.Harness
	Sink    turnSink
	Setup   func(context.Context) error
	// Codemode says the harness has exec, so its prompt names it.
	Codemode bool
	// Context fetches workspace instructions from compute, never from a provider's cwd.
	Context func(context.Context, contract.TurnID) ([]contract.ContextSection, error)
	// Attach stores an input's files in the box before Pi reads the input. It fails only when its context ends.
	Attach func(context.Context, contract.TurnInput) (contract.TurnInput, error)
	// Steered hears an engine-checked interrupt only after Pi successfully queues the input.
	Steered func(contract.Interrupt)
	// Models rewrites the box's models.json before a transfer whose turn brought a changed list. Nil: the file stays.
	Models func([]contract.TextOnlyModel) error
	// textOnly is the list the file holds, once a turn has brought one.
	textOnly []contract.TextOnlyModel
	// What the last transfer applied. Both start empty, so a new Pi process runs its transfer on the first turn:
	// box.hello started Pi on the session's profile, and only Pi knows whether the conversation fits that model.
	model         contract.ModelChoice
	compactTokens int
	mu            sync.Mutex
	active        contract.TurnID
	acknowledged  contract.TurnID // last turn whose output this process saw accepted
	settling      bool
	opening       bool // reconnecting before binding; no ledger is valid yet
	sent          map[contract.DeliverySeq]struct{}
	errors        chan error
	// A transfer or a download can take minutes, and a stop must reach it, so the channel keeps reading while it runs.
	ready        chan struct{}        // closes when Pi accepts the active turn
	transferring bool                 // Pi is preparing the turn and has not taken its inputs
	stopped      bool                 // a stop arrived while transferring
	holding      bool                 // steers wait in held: Pi has not accepted the turn, or one worker is sending them in order
	held         []contract.TurnSteer // in arrival order
	flushing     sync.WaitGroup
	turns        sync.WaitGroup  // the goroutine running each turn, which ends once finish has cleared the turn
	attaching    context.Context // ends with the turn, so a download cannot outlive it
	stopAttach   context.CancelFunc
	compacting   chan struct{} // set during a compaction before a quiet stop or a handoff summary; closes when it ends
	asking       string        // the handoff request whose summary is being made
	endAsk       func()        // ends that summary: it stops with its context, which Pi's Abort does not reach
	answering    int           // handoff answers not yet acknowledged by the engine; the conversation is not idle while any is
}

// ModelPin is what the conversation's model requests are for now: the active turn, and the handoff request a summary is being made for.
func (r *Runner) ModelPin() (contract.TurnID, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active, r.asking
}

// Turn is the turn running now, empty between turns. The session's tool calls belong to it.
func (r *Runner) Turn() contract.TurnID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func (r *Runner) Errors() <-chan error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.errors == nil {
		r.errors = make(chan error, 1)
	}
	return r.errors
}

func (r *Runner) Handle(ctx context.Context, message contract.BoxMessage) error {
	switch m := message.Body.(type) {
	case contract.TurnStart:
		if r.Setup != nil {
			if err := r.Setup(ctx); err != nil {
				return r.Sink.TurnOutput(ctx, contract.TurnEnded{Turn: m.Turn, Outcome: contract.TurnFailed, Error: "repository setup: " + err.Error(), Cause: contract.CauseSetupFailed})
			}
		}
		return r.start(ctx, m)
	case contract.TurnSteer:
		return r.steer(ctx, m)
	case contract.Compact:
		return r.compact(ctx, m)
	case contract.HandoffAsk:
		return r.handoffAsk(ctx, m)
	case contract.TurnStop:
		if m.Turn == "" {
			// A stop with no turn reaches work the agy harness's last turn left behind. It was queued while no turn ran, so one that
			// started or is ending since owns the next stop, and this one is not for it.
			r.mu.Lock()
			idle := r.active == "" && !r.settling
			r.mu.Unlock()
			if !idle {
				return nil
			}
			return r.Harness.Abort(ctx)
		}
		r.mu.Lock()
		active, transferring, ready := r.active == m.Turn, r.transferring, r.ready
		if active && transferring {
			r.stopped = true
			r.stopAttach()
		}
		r.mu.Unlock()
		if !active {
			return nil
		}
		if !transferring {
			// Pi can only stop a turn it has accepted.
			select {
			case <-ready:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return r.Harness.Abort(ctx)
	default:
		return fmt.Errorf("unsupported box message")
	}
}

// compact runs off the channel, so a wake can reach the runner meanwhile. An engine that restarted may ask again, and the
// one running answers both.
func (r *Runner) compact(ctx context.Context, ask contract.Compact) error {
	r.mu.Lock()
	if r.compacting != nil {
		r.mu.Unlock()
		return nil
	}
	if r.active != "" {
		r.mu.Unlock()
		return r.Sink.Compacted(ctx, contract.BoxCompactedRequest{Turn: ask.Turn}) // A wake got here first, so the box stays up.
	}
	done := make(chan struct{})
	r.compacting = done
	r.mu.Unlock()
	go func() {
		limited, cancel := context.WithTimeout(ctx, compactLimit)
		defer cancel()
		result, err := r.Harness.Compact(limited, ask.OverTokens)
		if limited.Err() != nil && ctx.Err() == nil {
			// Pi is still summarizing, and it refuses a prompt until it stops.
			err = errors.Join(err, r.Harness.Abort(ctx))
		}
		r.mu.Lock()
		r.compacting = nil
		r.mu.Unlock()
		close(done)
		answer := contract.BoxCompactedRequest{Turn: ask.Turn, Compacted: result.Compacted, TokensBefore: result.TokensBefore, TokensAfter: result.TokensAfter, Usage: result.Usage}
		if err != nil {
			answer.Error = err.Error()
		}
		if err := r.Sink.Compacted(ctx, answer); err != nil {
			log.Printf("compaction answer: %v", err)
		}
	}()
	return nil
}

func (r *Runner) pending(ctx context.Context, start contract.TurnStart, active contract.TurnID) ([]contract.TurnInput, error) {
	// The conversation is settled before the ledger is read: an input an earlier conversation took is no input this one has read. A
	// replay of the running turn leaves it as it is: the engine pinned the turn's conversation when it dispatched it.
	if binding := start.Conversation; binding != nil && active == "" {
		bound, ok := r.Harness.(conversations)
		if !ok {
			return nil, errors.New("this harness cannot open the conversation the engine binds")
		}
		if binding.Generation != bound.Generation() {
			// A compaction of the conversation being left has no use, and a new one cannot open while it runs.
			if err := r.stopCompaction(ctx); err != nil {
				return nil, err
			}
		}
		if err := bound.Bind(ctx, *binding); err != nil {
			return nil, err
		}
	}
	var pending []contract.TurnInput
	for _, input := range start.Inputs {
		delivered, err := r.Harness.Delivered(ctx, input.Delivery)
		if err != nil {
			return nil, err
		}
		if delivered {
			if err := r.Sink.DeliveryDone(ctx, start.Turn, input.Delivery); err != nil {
				return nil, err
			}
			continue
		}
		pending = append(pending, input)
	}
	return pending, nil
}

// handoffAsk answers the engine's request for a summary of an idle conversation before it is left. It runs off the channel as a
// compaction does, and a turn that arrives meanwhile waits for it or, in a new conversation, stops it. A repeat of the request being
// answered is the same request, answered once; a harness with no tool-free summary, a running turn or a compaction answers none.
func (r *Runner) handoffAsk(ctx context.Context, ask contract.HandoffAsk) error {
	answer := contract.HandoffResultRequest{Generation: ask.Generation, Request: ask.Request}
	source, ok := r.Harness.(handoffSummaries)
	r.mu.Lock()
	if r.asking == ask.Request {
		r.mu.Unlock()
		return nil
	}
	if !ok || r.active != "" || r.compacting != nil {
		r.answering++
		r.mu.Unlock()
		err := r.Sink.HandoffResult(ctx, answer)
		r.mu.Lock()
		r.answering--
		r.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	limited, cancel := context.WithTimeout(ctx, contract.HandoffTimeout)
	r.compacting, r.asking, r.endAsk = done, ask.Request, cancel
	r.answering++
	r.mu.Unlock()
	go func() {
		defer cancel()
		summary, err := source.HandoffSummary(limited, ask)
		r.mu.Lock()
		r.compacting, r.asking, r.endAsk = nil, "", nil
		r.mu.Unlock()
		close(done)
		if err != nil {
			log.Printf("handoff summary: %v", err)
			summary = ""
		}
		answer.Summary = summary
		if err := r.Sink.HandoffResult(ctx, answer); err != nil {
			log.Printf("handoff summary answer: %v", err)
		}
		r.mu.Lock()
		r.answering--
		r.mu.Unlock()
	}()
	return nil
}

func (r *Runner) start(ctx context.Context, start contract.TurnStart) error {
	r.Errors()
	if len(start.Inputs) == 0 {
		return fmt.Errorf("turn has no inputs")
	}
	r.mu.Lock()
	active, settling, opening, acknowledged := r.active, r.settling, r.opening, r.acknowledged
	r.mu.Unlock()
	// The channel and the outgoing queue reconnect independently. A replay
	// already in flight can arrive after the queued result was acknowledged.
	if acknowledged != "" && acknowledged == start.Turn {
		return nil
	}
	if active != "" && active != start.Turn {
		if settling {
			return errTurnSettling
		}
		return fmt.Errorf("turn already active")
	}
	if opening {
		return nil // replay while setup is running; the first start owns the attempt
	}
	var connect func(context.Context) error
	if h, ok := r.Harness.(turnSetup); ok && active == "" {
		var err error
		connect, err = h.setupTurn(start.Turn)
		if err != nil {
			return r.Sink.TurnOutput(ctx, contract.TurnEnded{Turn: start.Turn, Outcome: contract.TurnFailed, Error: err.Error(), Cause: contract.CauseSetupFailed})
		}
	}
	// A turn that opens its agent program or its conversation does so in the turn, where a failure fails the turn: on the channel it
	// would end the channel, and the replay would meet the same failure again.
	opening = connect != nil || start.Conversation != nil && active == ""
	pending := start.Inputs
	if !opening {
		var err error
		pending, err = r.pending(ctx, start, active)
		if err != nil || active != "" {
			return err
		}
	}
	ready := make(chan struct{})
	attaching, stopAttach := context.WithCancel(ctx)
	r.mu.Lock()
	r.active = start.Turn
	r.opening = opening
	r.ready = ready
	r.attaching, r.stopAttach = attaching, stopAttach
	r.holding = true
	r.sent = make(map[contract.DeliverySeq]struct{}, len(pending))
	for _, input := range pending {
		r.sent[input.Delivery] = struct{}{}
	}
	r.mu.Unlock()
	transferring := make(chan struct{})
	preparing := sync.OnceFunc(func() {
		r.mu.Lock()
		r.transferring = true
		r.mu.Unlock()
		close(transferring)
	})
	var readyOnce sync.Once
	started := func() { readyOnce.Do(func() { close(ready) }) }
	r.turns.Go(func() {
		defer stopAttach()
		var result contract.TurnEnded
		var err error
		cause := contract.CauseHarnessFailed
		// A running turn keeps its model, and a plain reconnect changes nothing. The next turn applies a change, and a
		// compaction trigger is part of one because Pi took the old one as a process argument.
		transfer := func() error {
			if start.Model.ID == "" || (start.Model == r.model && start.CompactTokens == r.compactTokens) {
				return nil
			}
			preparing()
			if r.Models != nil && start.TextOnlyModels != nil && !slices.Equal(start.TextOnlyModels, r.textOnly) {
				if err := r.Models(start.TextOnlyModels); err != nil {
					return err
				}
				r.textOnly = start.TextOnlyModels
			}
			moved, err := r.Harness.TransferModel(ctx, start.Turn, start.Model, start.CompactTokens, start.ModelInstructions)
			if errors.Is(err, harness.ErrRefused) {
				cause = contract.CauseSetModelFailed
			}
			if err != nil {
				return err
			}
			log.Printf("model transfer to %s: %s, %d to %d tokens. %s", start.Model.ID, moved.Path, moved.TokensBefore, moved.TokensAfter, moved.Reason)
			if moved.Path != harness.TransferAborted {
				r.model, r.compactTokens = start.Model, start.CompactTokens
			}
			return nil
		}
		// A wake can land during a compaction. Pi refuses a prompt until that ends, so the turn waits here, where a stop still
		// reaches it, and nothing has been read yet.
		compacted := func() {
			r.mu.Lock()
			compacting := r.compacting
			r.mu.Unlock()
			if compacting == nil {
				return
			}
			preparing()
			select {
			case <-compacting:
			case <-ctx.Done():
			}
		}
		attach := func() error {
			for i, input := range pending {
				if len(input.Files) == 0 {
					continue
				}
				preparing()
				var err error
				if pending[i], err = r.Attach(attaching, input); err != nil {
					return err
				}
			}
			return nil
		}
		prepare := func(fresh bool) error {
			compacted()
			attached := attach()
			r.mu.Lock()
			stopped := r.stopped
			r.mu.Unlock()
			if stopped {
				return errStopped
			}
			if attached != nil {
				return attached
			}
			if fresh {
				preparing()
				if err := r.Harness.NewConversation(ctx); err != nil {
					return err
				}
			}
			if err := transfer(); err != nil {
				return err
			}
			sections := start.Sections
			if r.Context != nil {
				preparing()
				workspace, err := r.Context(attaching, start.Turn)
				if attaching.Err() != nil {
					return errStopped
				}
				if err != nil {
					return err
				}
				sections = append(workspace, sections...)
			}
			if start.Instructions != "" {
				if r.Codemode {
					start.Instructions = contract.ExecPrompt(start.Instructions)
				}
				sections = append(sections, contract.ContextSection{Key: contract.ContextPreamble, Text: start.Instructions})
			}
			if err := r.Harness.SetPromptSections(ctx, sections); err != nil {
				return err
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.transferring = false
			if r.stopped {
				return errStopped
			}
			return nil
		}
		accepted := func() {
			started()
			r.mu.Lock()
			defer r.mu.Unlock()
			r.flushing.Go(func() { r.flushHeld(ctx) })
		}
		pendingChecked := !opening
		if opening {
			preparing()
			if connect != nil {
				err = connect(attaching)
			}
			if err == nil {
				err = attaching.Err()
			}
			if err == nil {
				var next []contract.TurnInput
				next, err = r.pending(attaching, start, "")
				if err == nil {
					pending = next
					pendingChecked = true
				}
			}
			r.mu.Lock()
			if r.stopped {
				err = errStopped
			}
			r.opening = err != nil
			r.mu.Unlock()
		}
		if err != nil {
			cause = contract.CauseSetupFailed
		} else if len(pending) > 0 {
			// Only start a fresh conversation when none of this turn's inputs were already delivered to the current one.
			if err = prepare(start.Fresh && len(pending) == len(start.Inputs)); err == nil {
				result, err = r.Harness.Start(ctx, start.Turn, pending, accepted)
			}
		} else {
			var settled bool
			result, settled, err = r.Harness.Recover(start.Turn, start.Inputs)
			if err == nil && !settled {
				if err = prepare(false); err == nil {
					result, err = r.Harness.Continue(ctx, start.Turn, accepted)
				}
			}
		}
		// A named stop can be waiting for a prompt that failed preflight.
		// Release that reader before settlement needs its next channel GET.
		started()
		// Settling comes first, so no steer starts another flush while this one ends.
		r.mu.Lock()
		r.settling = true
		r.mu.Unlock()
		stopAttach()
		r.flushing.Wait()
		// Pi queues a steer that came after its last check and reads it at its next run. The engine gives it to the next turn
		// instead, after a failed run as well, so Pi must not keep it. A dead Pi only logs.
		if clearErr := r.Harness.ClearQueue(ctx); clearErr != nil {
			log.Printf("clear Pi's queue: %v", clearErr)
		}
		if errors.Is(err, errStopped) {
			// Only a turn whose inputs never reached the native session stays NotStarted.
			// When some inputs were already delivered before a stop during prepare, keep
			// the remaining undelivered inputs unread for the next turn.
			cause := contract.CauseNotStarted
			var unread []contract.DeliverySeq
			if pendingChecked && len(pending) < len(start.Inputs) {
				cause = ""
				for _, input := range pending {
					unread = append(unread, input.Delivery)
				}
			}
			result = contract.TurnEnded{Turn: start.Turn, Outcome: contract.TurnOutcome("stopped"), Cause: cause, Unread: unread}
		} else if err != nil {
			result = contract.TurnEnded{Turn: start.Turn, Outcome: contract.TurnOutcome("failed"), Error: err.Error(), Cause: cause}
		}
		if err := r.finish(ctx, result); err != nil {
			select {
			case r.errors <- err:
			default:
			}
		}
	})
	select {
	case <-ready:
		return nil
	case <-transferring:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// stopCompaction stops a compaction or a handoff summary that is running and waits for it to end.
func (r *Runner) stopCompaction(ctx context.Context) error {
	r.mu.Lock()
	compacting, endAsk := r.compacting, r.endAsk
	r.mu.Unlock()
	if compacting == nil {
		return nil
	}
	if endAsk != nil {
		endAsk()
	} else if err := r.Harness.Abort(ctx); err != nil {
		return err
	}
	select {
	case <-compacting:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flushHeld sends the held steers in order, each once its files are in the box, and then stops holding. What the turn ends
// without sending stays in held, and finish hands it back.
func (r *Runner) flushHeld(ctx context.Context) {
	for {
		r.mu.Lock()
		if len(r.held) == 0 {
			r.holding = false
			r.mu.Unlock()
			return
		}
		next := r.held[0]
		attaching := r.attaching
		r.mu.Unlock()
		if len(next.Input.Files) > 0 {
			var err error
			if next.Input, err = r.Attach(attaching, next.Input); err != nil {
				return
			}
		}
		r.mu.Lock()
		r.held = r.held[1:]
		r.mu.Unlock()
		delivered, err := r.Harness.Delivered(ctx, next.Input.Delivery)
		if err != nil {
			select {
			case r.errors <- err:
			default:
			}
			continue
		}
		if delivered {
			if err := r.Sink.DeliveryDone(ctx, r.Turn(), next.Input.Delivery); err != nil {
				select {
				case r.errors <- err:
				default:
				}
			}
			continue
		}
		if err := r.forward(ctx, next); err != nil {
			select {
			case r.errors <- err:
			default:
			}
		}
	}
}

func (r *Runner) steer(ctx context.Context, input contract.TurnSteer) error {
	r.mu.Lock()
	opening := r.opening
	r.mu.Unlock()
	if !opening {
		delivered, err := r.Harness.Delivered(ctx, input.Input.Delivery)
		if err != nil {
			return err
		}
		if delivered {
			return r.Sink.DeliveryDone(ctx, r.Turn(), input.Input.Delivery)
		}
	}
	r.mu.Lock()
	if r.active == "" || r.settling {
		r.mu.Unlock()
		return errTurnSettling
	}
	if _, exists := r.sent[input.Input.Delivery]; exists {
		r.mu.Unlock()
		return nil
	}
	r.sent[input.Input.Delivery] = struct{}{}
	if r.holding {
		r.held = append(r.held, input)
		r.mu.Unlock()
		return nil
	}
	// A download can take minutes, so it runs off the channel, and later steers line up behind it.
	if len(input.Input.Files) > 0 {
		r.holding = true
		r.held = append(r.held, input)
		r.flushing.Go(func() { r.flushHeld(ctx) })
		r.mu.Unlock()
		return nil
	}
	// The turn waits for the forward before it clears Pi's queue, so the steer cannot land after the clear.
	r.flushing.Add(1)
	defer r.flushing.Done()
	r.mu.Unlock()
	return r.forward(ctx, input)
}

func (r *Runner) forward(ctx context.Context, input contract.TurnSteer) error {
	var err error
	switch input.Queue {
	case contract.QueueSteer:
		if err = r.Harness.Steer(ctx, input.Input); err == nil && r.Steered != nil && input.Interrupt != nil {
			r.Steered(*input.Interrupt)
		}
	case contract.QueueFollowUp:
		err = r.Harness.FollowUp(ctx, input.Input)
	default:
		err = fmt.Errorf("unknown turn queue")
	}
	if err != nil {
		r.mu.Lock()
		delete(r.sent, input.Input.Delivery)
		r.mu.Unlock()
	}
	if errors.Is(err, harness.ErrNoTurn) {
		return nil // The engine gives a steer the box never reported done to the next turn.
	}
	return err
}

func (r *Runner) finish(ctx context.Context, result contract.TurnEnded) error {
	r.mu.Lock()
	ids := make([]contract.DeliverySeq, 0, len(r.sent))
	if !r.opening {
		for id := range r.sent {
			ids = append(ids, id)
		}
	}
	held := r.held
	r.mu.Unlock()
	deliveredSet := make(map[contract.DeliverySeq]bool, len(ids))
	for _, id := range ids {
		delivered, err := r.Harness.Delivered(ctx, id)
		if err != nil {
			return err
		}
		if delivered {
			deliveredSet[id] = true
			if err := r.Sink.DeliveryDone(ctx, result.Turn, id); err != nil {
				return err
			}
		}
	}
	for _, left := range held {
		if !deliveredSet[left.Input.Delivery] {
			result.Unread = append(result.Unread, left.Input.Delivery)
		}
	}
	if err := r.Sink.TurnOutput(ctx, result); err != nil {
		return err
	}
	r.mu.Lock()
	r.acknowledged = r.active
	r.active = ""
	r.opening = false
	r.settling = false
	r.sent = nil
	r.transferring, r.stopped, r.holding, r.held = false, false, false, nil
	r.mu.Unlock()
	return nil
}
