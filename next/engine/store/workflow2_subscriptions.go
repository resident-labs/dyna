package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"sync"

	"github.com/resident-labs/dyna/contract"
)

// Workflow2Fed is an item a subscription added to an inbox, for the engine to announce: pages hear of the item, and the live run
// that holds the name, if any, hears that items wait.
type Workflow2Fed struct {
	Room contract.RoomID
	Item contract.WorkflowItemID
	Run  contract.WorkflowRunID
}

// fedItems collects what subscriptions fed inboxes until the engine takes it. A write that rolled back leaves a stale entry, which
// costs one needless announcement.
type fedItems struct {
	mu    sync.Mutex
	items []Workflow2Fed
}

// TakeWorkflow2Fed returns and forgets the items subscriptions fed inboxes since the last call.
func (s *Store) TakeWorkflow2Fed() []Workflow2Fed {
	s.fed.mu.Lock()
	defer s.fed.mu.Unlock()
	items := s.fed.items
	s.fed.items = nil
	return items
}

// queueInbox adds each part of an event that passes the subscription's filters to its inbox, as an item from the engine that
// carries the event, keyed by the subscription's key template.
func (s *Store) queueInbox(ctx context.Context, tx *sql.Tx, sub Subscription, event contract.Event) error {
	return keyedEvents(sub, event, func(key string, event contract.Event) error {
		return s.feedInbox(ctx, tx, sub, key, event)
	})
}

func (s *Store) feedInbox(ctx context.Context, tx *sql.Tx, sub Subscription, key string, event contract.Event) error {
	id, err := workflow2ItemID()
	if err != nil {
		return err
	}
	added, err := addWorkflow2Item(ctx, tx, Workflow2NewItem{ID: id, Room: sub.Room, Name: sub.Inbox, Key: key, From: contract.Principal{Kind: contract.PrincipalEngine}, Subscription: sub.ID, Event: &event, Latest: sub.Latest, At: event.Time})
	if err != nil {
		return err
	}
	s.fed.mu.Lock()
	s.fed.items = append(s.fed.items, Workflow2Fed{Room: sub.Room, Item: added.Item, Run: added.Run})
	s.fed.mu.Unlock()
	return nil
}

// QueueScheduledInbox records a schedule's tick and adds it to the subscription's inbox as an item, moving the schedule on. Ticks
// always coalesce, keyed by the subscription's key or else its ID, so at most one waits while nobody takes them.
func (s *Store) QueueScheduledInbox(ctx context.Context, sub Subscription, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND enabled=1 AND due_at=?", nextDue(sub, event.Time), sub.ID, millis(sub.DueAt))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		event.Seq = seq
		key := sub.Key
		if key == "" {
			key = string(sub.ID)
		}
		sub.Latest = true
		return s.feedInbox(ctx, tx, sub, key, event)
	})
}

// workflow2ItemID is an item ID made in the store, as the store makes its own event IDs.
func workflow2ItemID() (contract.WorkflowItemID, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return contract.WorkflowItemID("wi_" + hex.EncodeToString(id[:])), nil
}
