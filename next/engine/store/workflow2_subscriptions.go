package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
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

// keyedEvents gives each one-PR or one-issue part of an event that passes the subscription's filters to queue, with its key. A
// batched notification splits first, so different PRs in one poll never share a key.
func keyedEvents(sub Subscription, event contract.Event, queue func(key string, event contract.Event) error) error {
	events := []contract.Event{event}
	if changed, ok := event.Body.(contract.PrChanged); ok {
		events = nil
		for _, change := range changed.Changes {
			one := event
			one.Body = contract.PrChanged{Session: changed.Session, Changes: []contract.PrChange{change}}
			events = append(events, one)
		}
	}
	if changed, ok := event.Body.(contract.IssueChanged); ok {
		events = nil
		for _, change := range changed.Changes {
			one := event
			one.Body = contract.IssueChanged{Session: changed.Session, Changes: []contract.IssueChange{change}}
			events = append(events, one)
		}
	}
	for _, event := range events {
		var repo contract.RepoName
		var number int
		switch b := event.Body.(type) {
		case contract.PrChanged:
			c := b.Changes[0]
			repo, number = c.PR.Repo, c.PR.Number
			if !sub.IncludeOwn {
				var kinds []contract.PrChangeKind
				for _, kind := range c.Kinds {
					allowed := true
					switch kind {
					case contract.PrChangeComment, contract.PrChangeChangesRequested, contract.PrChangeApproved, contract.PrChangeMetadata:
						allowed = !slices.Contains(c.OwnKinds, kind)
					}
					if allowed {
						kinds = append(kinds, kind)
					}
				}
				if len(kinds) == 0 {
					continue
				}
				c.Kinds = kinds
				event.Body = contract.PrChanged{Session: b.Session, Changes: []contract.PrChange{c}}
			}
		case contract.IssueChanged:
			// Issues carry actors in Outside; PR review provenance is summarized per kind in OwnKinds.
			c := b.Changes[0]
			repo, number = c.Issue.Repo, c.Issue.Number
			if !sub.IncludeOwn {
				var kinds []contract.PrChangeKind
				for _, kind := range c.Kinds {
					allowed := true
					switch kind {
					case contract.PrChangeComment:
						allowed = slices.ContainsFunc(c.Comments, func(comment contract.PrComment) bool { return comment.Outside })
					case contract.PrChangeMetadata:
						allowed = slices.ContainsFunc(c.Actions, func(action contract.GitHubItem) bool { return action.Outside })
					}
					if allowed {
						kinds = append(kinds, kind)
					}
				}
				if len(kinds) == 0 {
					continue
				}
				c.Kinds = kinds
				event.Body = contract.IssueChanged{Session: b.Session, Changes: []contract.IssueChange{c}}
			}
		case contract.CIFinished:
			repo, number = b.Repo, b.Number
		case contract.GitMainUpdated:
			repo = b.Repo
		case contract.GitMainCIFinished:
			repo = b.Repo
		case interface{ Item() contract.GitHubItem }:
			item := b.Item()
			repo, number = item.Repo, item.Number
			if !sub.IncludeOwn && !item.Outside {
				switch item.Action {
				case contract.GitHubOpened, contract.GitHubMerged, contract.GitHubClosed, contract.GitHubReopened, contract.GitHubForcePushed, contract.GitHubReadyForReview, contract.GitHubConvertedToDraft:
				default:
					continue
				}
			}
		}
		if !contract.MatchesWhere(sub.Where, event.Body) {
			continue
		}
		key := strings.NewReplacer("{repo}", string(repo), "{number}", strconv.Itoa(number)).Replace(sub.Key)
		if err := queue(key, event); err != nil {
			return err
		}
	}
	return nil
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
