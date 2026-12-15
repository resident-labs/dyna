// Package live owns transient engine state and its notifications.
package live

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Live holds live state. Activity publication takes activityMu, then Session.mu,
// then mu. Publish runs under Session.mu and uses non-blocking sends. Code under
// mu takes no other lock and sends no channel messages. wakeMu never overlaps mu.
type Live struct {
	mu              sync.Mutex
	activityMu      sync.Mutex
	sessions        map[contract.SessionID]*Session
	activityCount   uint64
	shellGeneration atomic.Uint64
	subscribers     map[*Subscription]contract.RoomID
	wakeMu          sync.Mutex
	wakePending     map[contract.SessionID]struct{}
	wakeSignal      chan struct{}
	deliver         func(map[contract.SessionID]struct{})
}

// Session is a stable handle. Its mutex guards all its fields.
type Session struct {
	mu              sync.Mutex
	live            *Live
	id              contract.SessionID
	removed         bool
	activity        contract.TurnActivity
	activityOrder   uint64
	activityAt      time.Time
	channel         *Channel
	workspaceChange chan struct{}
	runtime         *RuntimeLink
	stale           bool
	refresh         string
	refreshWake     bool
	computer        *computerState
	shell           *shellWatch
	terminals       int
}

// Subscription uses mu to serialize sends with close.
type Subscription struct {
	mu     sync.Mutex
	ch     chan contract.Event
	closed bool
}

func New(deliver func(map[contract.SessionID]struct{})) *Live {
	return &Live{sessions: make(map[contract.SessionID]*Session), subscribers: make(map[*Subscription]contract.RoomID), wakePending: make(map[contract.SessionID]struct{}), wakeSignal: make(chan struct{}, 1), deliver: deliver}
}

func (l *Live) Subscribe(room contract.RoomID, capacity int) (*Subscription, chan contract.Event) {
	sub := &Subscription{ch: make(chan contract.Event, capacity)}
	l.mu.Lock()
	l.subscribers[sub] = room
	l.mu.Unlock()
	return sub, sub.ch
}

func (l *Live) Unsubscribe(sub *Subscription) {
	l.mu.Lock()
	delete(l.subscribers, sub)
	l.mu.Unlock()
}

// Publish copies subscribers under mu and sends outside it. A full subscriber closes
// for every event it cannot take, so it reconnects and catches up from the store.
func (l *Live) Publish(room contract.RoomID, event contract.Event, ownerOnly bool) {
	l.mu.Lock()
	var targets []*Subscription
	for sub, target := range l.subscribers {
		if target == "" || !ownerOnly && target == room {
			targets = append(targets, sub)
		}
	}
	l.mu.Unlock()
	for _, sub := range targets {
		sub.mu.Lock()
		if !sub.closed {
			select {
			case sub.ch <- event:
			default:
				close(sub.ch)
				sub.closed = true
			}
		}
		closed := sub.closed
		sub.mu.Unlock()
		if closed {
			l.Unsubscribe(sub)
		}
	}
}

// CreateSession publishes a handle; the caller must validate it against the store.
func (l *Live) CreateSession(id contract.SessionID) (*Session, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[id]
	if s == nil {
		s = &Session{live: l, id: id}
		l.sessions[id] = s
	}
	return s, true
}

// LookupSession does not create state.
func (l *Live) LookupSession(id contract.SessionID) (*Session, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.sessions[id]
	return s, ok
}

// NotifyMCPRefresh notifies every connected box channel that mounted add-on bundles changed.
func (l *Live) NotifyMCPRefresh(version uint64) {
	l.mu.Lock()
	sessions := make([]*Session, 0, len(l.sessions))
	for _, s := range l.sessions {
		sessions = append(sessions, s)
	}
	l.mu.Unlock()
	for _, s := range sessions {
		if !s.Lock() {
			continue
		}
		if s.channel != nil {
			s.channel.NotifyMCPRefresh(version)
		}
		s.Unlock()
	}
}

// RetireSession retires the current handle, if any.
func (l *Live) RetireSession(id contract.SessionID) *Session {
	s, ok := l.LookupSession(id)
	if !ok {
		return nil
	}
	return l.RetireHandle(s)
}

// RetireHandle removes only this handle and returns it locked for teardown.
func (l *Live) RetireHandle(s *Session) *Session {
	s.mu.Lock()
	l.mu.Lock()
	if s.removed || l.sessions[s.id] != s {
		l.mu.Unlock()
		s.mu.Unlock()
		return nil
	}
	delete(l.sessions, s.id)
	s.removed = true
	l.mu.Unlock()
	s.notifyWorkspaceChange()
	return s
}

// PublishActivity serializes updates and publication so streams see the same order as lists.
func (s *Session) PublishActivity(room contract.RoomID, activity contract.TurnActivity, event contract.Event) bool {
	l := s.live
	l.activityMu.Lock()
	defer l.activityMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removed {
		return false
	}
	l.mu.Lock()
	l.activityCount++
	if activity.Finished == nil { // a finished call is passed on, and the session's latest label stays
		s.activity, s.activityOrder, s.activityAt = activity, l.activityCount, event.Time.UTC()
	}
	l.mu.Unlock()
	l.Publish(room, event, false)
	return true
}

// Activity returns the last activity, its global order, and when it began, or zero values.
func (l *Live) Activity(id contract.SessionID) (contract.TurnActivity, uint64, time.Time) {
	s, ok := l.LookupSession(id)
	if !ok {
		return contract.TurnActivity{}, 0, time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removed {
		return contract.TurnActivity{}, 0, time.Time{}
	}
	return s.activity, s.activityOrder, s.activityAt
}

// Wake queues store notifications without taking mu.
func (l *Live) Wake(ids []contract.SessionID, events []contract.Event) {
	l.wakeMu.Lock()
	defer l.wakeMu.Unlock()
	for _, id := range ids {
		l.wakePending[id] = struct{}{}
	}
	for _, event := range events {
		switch body := event.Body.(type) {
		case contract.TurnEnded:
			l.wakePending[body.Session] = struct{}{}
		case contract.BoxChanged:
			l.wakePending[body.Session] = struct{}{}
		}
	}
	if len(l.wakePending) != 0 {
		select {
		case l.wakeSignal <- struct{}{}:
		default:
		}
	}
}

// Run drains wakes without holding wakeMu while it delivers them.
func (l *Live) Run(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-l.wakeSignal:
		}
		l.wakeMu.Lock()
		pending := l.wakePending
		l.wakePending = make(map[contract.SessionID]struct{})
		l.wakeMu.Unlock()
		l.deliver(pending)
	}
}
