package model

import (
	"net/http"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Drain refuses new model work and lets admitted workers finish the tools
// requested by their last model response. All links share one shutdown budget.
type Drain struct {
	mu                    sync.Mutex
	draining              bool
	active, rounds, calls int
	zero                  chan struct{}
}

func NewDrain() *Drain { return &Drain{zero: make(chan struct{})} }

// WorkerDrain belongs to exactly one provider link. A turn can outlive the
// last byte of its model stream: its tools haven't even been issued yet.
// Never count that gap as a delivered tool result. Requests have their own
// independent holds, including concurrent subcalls and ACP tools.
type WorkerDrain struct {
	d *Drain
	// Under d.mu. A nil map means that this link has gone away. Values count
	// outstanding model responses, not tool calls.
	turns  map[contract.TurnID]int
	resume contract.TurnID // speculative until a fresh hello or actual work
}

func (d *Drain) Worker() *WorkerDrain {
	return &WorkerDrain{d: d, turns: make(map[contract.TurnID]int)}
}

// Start fences the final send, not just the earlier dispatch transaction.
func (l *WorkerDrain) Start(turn contract.TurnID) bool {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.draining || l.turns == nil {
		return false
	}
	l.hold(turn)
	return true
}

// Resume runs before the link opens. A warm worker may have a tool batch
// left to issue without another Start, Context or model request.
func (l *WorkerDrain) Resume(turn contract.TurnID) {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	if !l.d.draining && l.turns != nil {
		l.hold(turn)
		l.resume = turn
	}
}

// FreshHello mirrors the preflight reset when a new session process opens
// the generation. It has no batch in memory and still needs its Start.
func (l *WorkerDrain) FreshHello() {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	if l.resume != "" {
		l.release(l.resume)
		l.resume = ""
	}
}

func (l *WorkerDrain) hold(turn contract.TurnID) {
	l.resume = ""
	if _, held := l.turns[turn]; !held {
		l.turns[turn] = 0
		l.d.active++
		l.d.rounds++
	}
}

func (l *WorkerDrain) Settled(turn contract.TurnID) {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	l.release(turn)
}

func (l *WorkerDrain) release(turn contract.TurnID) {
	if _, held := l.turns[turn]; held {
		delete(l.turns, turn)
		l.d.rounds--
		l.d.finish()
	}
}

func (l *WorkerDrain) CloseLink() {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	for turn := range l.turns {
		l.release(turn)
	}
	l.turns = nil
}

// Call admits compute while an open round can still produce more work. A
// completed drain cannot be reopened, even before the transports are closed.
func (l *WorkerDrain) Call() (finish func()) {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.turns == nil || d.draining && d.active == 0 {
		return nil
	}
	d.active++
	d.calls++
	return d.finishCall
}

func (d *Drain) finishCall() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls--
	d.finish()
}

// ProxyResponse runs before releasing the admitted call. Pinned MCP proxies
// read through EOF, so they cannot close early like a single-JSON client.
// During shutdown keep the checked turn through its next boundary. Before
// shutdown allow one second for the final HTTP/2 frame after handler return.
// This grace covers a racing shutdown, not proof of delivery. An old MCP
// reply must not hold an hours-long ACP turn through an unrelated restart.
func (l *WorkerDrain) ProxyResponse(turn contract.TurnID) {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.turns == nil {
		return
	}
	if d.draining {
		l.hold(turn)
		return
	}
	d.allowEOF()
}

// ACP agents have no compute Context or engine-visible model stream.
// AgentStarted proves the launch arrived. Allow its EOF-only reply the same
// grace as MCP, or keep the launch hold if shutdown is already in progress.
func (l *WorkerDrain) ACPAgentStarted(turn contract.TurnID) {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := l.turns[turn]; held && !d.draining {
		l.release(turn)
		d.allowEOF()
	}
}

func (d *Drain) allowEOF() {
	d.active++
	d.calls++
	time.AfterFunc(time.Second, d.finishCall)
}

func (d *Drain) Wrap(next http.Handler) http.Handler {
	return d.wrap(next, false, nil, "")
}

// Conversation gives a worker positive evidence that it may send an unsent
// request on the replacement link. A lost stream alone is never such evidence.
func (d *Drain) Conversation(next http.Handler) http.Handler {
	return d.wrap(next, true, nil, "")
}

func (l *WorkerDrain) Model(turn contract.TurnID, next http.Handler) http.Handler {
	return l.d.wrap(next, true, l, turn)
}

func (d *Drain) wrap(next http.Handler, conversation bool, worker *WorkerDrain, turn contract.TurnID) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		draining := d.draining
		// Include any refusal already being sent when the last admitted
		// response lands. A completed drain cannot be reopened.
		track := !draining || (conversation && d.active != 0)
		if track {
			d.active++
		}
		// A handoff has no turn. A refused parallel model request can't
		// speak for another response still streaming on this same turn.
		round := worker != nil && worker.turns != nil && turn != "" && r.Method == http.MethodPost
		if round {
			if !draining {
				worker.hold(turn)
				worker.turns[turn]++
			} else if worker.turns[turn] == 0 {
				// Transfer only the gap hold to this refusal's receipt. This
				// isn't proof that any other request finished.
				worker.release(turn)
			}
		}
		d.mu.Unlock()
		if track {
			done := func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				if round && !draining && worker.turns[turn] > 0 {
					worker.turns[turn]--
				}
				d.finish()
			}
			// HTTP/2 sends END_STREAM *after* the handler returns. The link
			// releases the count after both return and worker consumption.
			if link, ok := w.(interface{ AfterModelDelivery(func()) }); conversation && ok {
				link.AfterModelDelivery(done)
			} else {
				defer done()
			}
		}
		if draining {
			if conversation {
				w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				<-r.Context().Done()
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (d *Drain) finish() {
	d.active--
	if d.draining && d.active == 0 {
		close(d.zero)
	}
}

func (d *Drain) Pending() (models, rounds, calls int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active - d.rounds - d.calls, d.rounds, d.calls
}

// Begin prevents new calls and returns a channel closed when admitted calls finish.
func (d *Drain) Begin() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.draining {
		d.draining = true
		if d.active == 0 {
			close(d.zero)
		}
	}
	return d.zero
}
