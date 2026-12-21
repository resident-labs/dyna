package engine

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/engine/providerhost"
)

// runtimeLines queues unopened turns by provider activation. The manager
// answers each request without queueing it, so only the head asks for a slot.
// Session turns and workflow agents alternate when both are waiting. A live
// worker never waits: a resume behind the head can still reattach to one,
// and an admitted turn's reconnect takes no ticket.
type runtimeLines struct {
	mu    sync.Mutex
	lines map[int64]*runtimeLine // by activation generation
}

type runtimeLine struct {
	tickets []*runtimeTicket // chosen head, then all other tickets in arrival order
	// The head is a fresh start the provider refused only because a new
	// HOME doesn't fit. A resume needs no new room, so while this lasts the
	// oldest resume may ask for a slot too. Any other refusal ends it.
	noRoom bool
}

type runtimeTicket struct {
	agent bool
	fresh bool
	wake  chan struct{} // its turn came
}

func (t *runtimeTicket) notify() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// firstResume is the oldest resume behind the head, regardless of class.
func (l *runtimeLine) firstResume() *runtimeTicket {
	for _, t := range l.tickets[1:] {
		if !t.fresh {
			return t
		}
	}
	return nil
}

type runtimeStart int

const (
	startSlot  runtimeStart = iota // may take a free slot
	startLive                      // a resume behind the line: only a live worker
	startLater                     // a fresh start behind the line: no host call
)

// runtimeAdmission is one link's place in line, from its first unopened
// attempt until the provider accepts it or the link gives up. The zero value
// holds no ticket.
type runtimeAdmission struct {
	stop       <-chan struct{} // a stop request claims again without jumping the line
	reconnect  bool            // an agent after launch: admitted work never queues
	lines      *runtimeLines
	activation int64
	ticket     *runtimeTicket
	delay      time.Duration
}

// take queues an unopened attempt before its first host call, so a younger
// link can't take a slot while this one asks for it, even during a long
// scratch scan. It returns how this attempt may ask.
func (l *runtimeLines) take(a *runtimeAdmission, activation int64, agentKey string, fresh bool) runtimeStart {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a.ticket == nil {
		if l.lines == nil {
			l.lines = make(map[int64]*runtimeLine)
		}
		if l.lines[activation] == nil {
			l.lines[activation] = &runtimeLine{}
		}
		a.lines, a.activation, a.ticket = l, activation, &runtimeTicket{agent: agentKey != "", wake: make(chan struct{}, 1)}
		l.lines[activation].tickets = append(l.lines[activation].tickets, a.ticket)
	}
	line := l.lines[a.activation]
	a.ticket.fresh = fresh
	// This attempt answers any earlier wake. One during it asks for another.
	select {
	case <-a.ticket.wake:
	default:
	}
	switch {
	case line.tickets[0] == a.ticket:
		// Its last storage refusal no longer holds once it asks again. A
		// resume already asking keeps going.
		line.noRoom = false
		return startSlot
	case !fresh && line.noRoom && line.firstResume() == a.ticket:
		return startSlot
	case fresh:
		return startLater
	}
	return startLive
}

// answered records the provider's answer to this link's slot request. Only a
// refused fresh start at the head can show that slots aren't what's missing.
func (a *runtimeAdmission) answered(err error, took time.Duration) {
	if a.ticket == nil || !errors.Is(err, providerhost.ErrCapacity) {
		return
	}
	// A full manager answers at once and is asked again within a second. A
	// refused scan backs off in proportion to the scan.
	a.delay = min(max(2*took, time.Second), 15*time.Second)
	a.lines.mu.Lock()
	defer a.lines.mu.Unlock()
	line := a.lines.lines[a.activation]
	line.noRoom = errors.Is(err, providerhost.ErrNoRoom) && line.tickets[0] == a.ticket
	if next := line.firstResume(); line.noRoom && next != nil {
		next.notify()
	}
}

// leave gives up this link's place: the provider accepted it, or the link
// ended. The next link's turn comes at once, since another slot may be free.
func (a *runtimeAdmission) leave() {
	if a.ticket == nil {
		return
	}
	a.lines.mu.Lock()
	defer a.lines.mu.Unlock()
	line := a.lines.lines[a.activation]
	ticket := a.ticket
	a.ticket = nil
	index := slices.Index(line.tickets, ticket)
	line.tickets = slices.Delete(line.tickets, index, index+1)
	switch {
	case len(line.tickets) == 0:
		delete(a.lines.lines, a.activation)
	case index == 0:
		line.noRoom = false
		// Promote the oldest waiter of the other class, if any. Leave the
		// rest in arrival order so the disk exception still selects the oldest resume.
		for i, next := range line.tickets {
			if next.agent != ticket.agent {
				copy(line.tickets[1:], line.tickets[:i])
				line.tickets[0] = next
				break
			}
		}
		line.tickets[0].notify()
	case line.noRoom:
		if next := line.firstResume(); next != nil {
			next.notify()
		}
	}
}

// wait paces the attempt after a capacity refusal. Behind the line it waits
// for its turn without host calls. It returns false once ctx ends.
func (a *runtimeAdmission) wait(ctx context.Context) bool {
	var due <-chan time.Time
	var turn <-chan struct{}
	if a.ticket == nil {
		// An admitted turn restarting a dead worker keeps the old pacing.
		// Jitter keeps such links from all launching together.
		a.delay = min(max(2*a.delay, time.Second), 15*time.Second)
		due = time.After(a.delay - rand.N(a.delay/4))
	} else {
		a.lines.mu.Lock()
		head := a.lines.lines[a.activation].tickets[0] == a.ticket
		a.lines.mu.Unlock()
		if turn = a.ticket.wake; head {
			due = time.After(max(a.delay, time.Second))
		}
	}
	select {
	case <-ctx.Done():
		return false
	case <-a.stop:
		// A repeated stop cannot bypass pacing if the launch was ambiguous.
		a.stop = nil
	case <-turn:
	case <-due:
	}
	return ctx.Err() == nil
}
