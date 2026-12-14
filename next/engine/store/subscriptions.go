package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// defaultEvents lists what wakes root by default: engine notices and the default branch moving (spec 7.2, 8.5).
var defaultEvents = []contract.EventType{"notice.posted", "git.main_updated"}

// maxQueuedRuns bounds the events waiting for a subscription's Runs. A burst past it stays in the room log but starts no Run.
const maxQueuedRuns = 256

// roomSubscriptions selects a room's subscriptions: its own, its sessions', and a machine one that wakes a session here.
const roomSubscriptions = `room=?1 OR session IN (SELECT id FROM sessions WHERE room=?1) OR (wake_kind='session' AND wake_id IN (SELECT id FROM sessions WHERE room=?1))`

// subscriptionCursor is the meta key of the last event dispatch has seen.
const subscriptionCursor = "subscription_seq"

// ErrSubscriptionTarget refuses a subscription for a session that has closed.
var ErrSubscriptionTarget = errors.New("subscription session is closed")

// Subscription is a stored subscription with its schedule and its last result.
type Subscription struct {
	Waiting int
	contract.Subscription
	Period    time.Duration // Every, read; zero for an event subscription
	Disabled  bool
	Default   bool
	DueAt     time.Time // zero when nothing is due
	HoldUntil time.Time // the end of a failure backoff
	Failures  int
	LastAt    time.Time
	Last      contract.HookResult
	LastSeq   int64 // the last hook.due event of a scheduled Wake
	Running   bool
	Held      bool // its room or its target's room is paused or going away
}

// HookRun is one Run in progress. The row exists from placement until its result is stored.
type HookRun struct {
	ID           contract.BoxID
	Subscription contract.SubscriptionID
	Room         contract.RoomID
	Host         contract.HostName
	Size         contract.BoxSizeName
	StartedAt    time.Time
}

// DefaultSubscriptionID names a room's own subscription for root, so a backfill and a new room agree.
func DefaultSubscriptionID(id contract.RoomID) contract.SubscriptionID {
	return contract.SubscriptionID("sub_" + string(id))
}

func millis(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func nullText[T ~string](value T) *string {
	if value == "" {
		return nil
	}
	text := string(value)
	return &text
}

func insertDefaultSubscription(ctx context.Context, tx *sql.Tx, id contract.RoomID, root contract.SessionID, at time.Time) error {
	return insertSubscription(ctx, tx, contract.Subscription{ID: DefaultSubscriptionID(id), Scope: contract.ScopeRoom, Room: id, On: defaultEvents, Wake: root}, at)
}

// wakePrincipal is whom a Wake delivers to.
func wakePrincipal(sub Subscription) contract.Principal {
	return contract.Principal{Kind: contract.PrincipalSession, Session: sub.Wake}
}

// insertSubscription stores sub. Every is stored as every_ms, and a Wake as wake_kind session with wake_id.
func insertSubscription(ctx context.Context, tx *sql.Tx, sub contract.Subscription, at time.Time) error {
	var wakeKind contract.PrincipalKind
	if sub.Wake != "" {
		wakeKind = contract.PrincipalSession
	}
	var image string
	var size contract.BoxSizeName
	var host contract.HostName
	if sub.Run != nil {
		image, size, host = sub.Run.Image, sub.Run.Size, sub.Run.Host
	}
	period, err := sub.Every.Parse()
	if err != nil {
		return err
	}
	var due int64
	if period > 0 {
		due = at.UnixMilli() + period.Milliseconds()
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO subscriptions(id,scope,room,session,every_ms,wake_kind,wake_id,run_image,run_size,run_host,created_at,due_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
		sub.ID, sub.Scope, nullText(sub.Room), nullText(sub.Session), period.Milliseconds(), wakeKind, sub.Wake, image, size, host, at.UnixMilli(), due)
	if err != nil {
		return err
	}
	if sub.Workflow != nil {
		body, err := json.Marshal(sub.Workflow.Args)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_subscriptions(sub,script,args,key,latest,parent,include_own) VALUES(?,?,?,?,?,?,?)", sub.ID, sub.Workflow.Script, string(body), sub.Key, sub.Latest, sub.Parent, sub.IncludeOwn); err != nil {
			return err
		}
	}
	if sub.Inbox != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO wf_inbox_subscriptions(sub,name,key,latest,include_own) VALUES(?,?,?,?,?)", sub.ID, sub.Inbox, sub.Key, sub.Latest, sub.IncludeOwn); err != nil {
			return err
		}
	}
	for _, kind := range sub.On {
		if _, err := tx.ExecContext(ctx, "INSERT INTO subscription_events(sub,event_type) VALUES(?,?)", sub.ID, kind); err != nil {
			return err
		}
	}
	for pos, clause := range sub.Where {
		if _, err := tx.ExecContext(ctx, "INSERT INTO subscription_where(sub,pos,clause) VALUES(?,?,?)", sub.ID, pos, clause); err != nil {
			return err
		}
	}
	if sub.Run == nil {
		return nil
	}
	for pos, arg := range sub.Run.Command {
		if _, err := tx.ExecContext(ctx, "INSERT INTO subscription_args(sub,pos,arg) VALUES(?,?,?)", sub.ID, pos, arg); err != nil {
			return err
		}
	}
	for _, file := range sub.Run.Files {
		if _, err := tx.ExecContext(ctx, "INSERT INTO subscription_files(sub,path,body) VALUES(?,?,?)", sub.ID, file.Path, file.Body); err != nil {
			return err
		}
	}
	return nil
}

// AddSubscription stores a checked subscription. A schedule first fires one period from now.
func (s *Store) AddSubscription(ctx context.Context, sub contract.Subscription, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if sub.Room != "" {
			if err := refuseNewWork(ctx, tx, sub.Room); err != nil {
				return err
			}
		}
		for _, session := range []contract.SessionID{sub.Session, sub.Wake} {
			if session == "" {
				continue
			}
			var open bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND closed_at IS NULL)", session).Scan(&open); err != nil {
				return err
			}
			if !open {
				return ErrSubscriptionTarget
			}
		}
		return insertSubscription(ctx, tx, sub, at)
	})
}

const subscriptionSelect = `SELECT s.id,s.scope,COALESCE(s.room,''),COALESCE(s.session,''),s.every_ms,s.wake_kind,s.wake_id,s.run_image,s.run_size,s.run_host,s.enabled,s.due_at,s.hold_until,s.failures,s.last_at,s.last_result,s.last_seq,
(EXISTS(SELECT 1 FROM subscription_runs u WHERE u.sub=s.id) OR EXISTS(SELECT 1 FROM workflow_runs r WHERE r.sub=s.id AND r.key='' AND r.state='running')),
EXISTS(SELECT 1 FROM rooms r WHERE (r.paused_at IS NOT NULL OR r.state!='open') AND r.id IN (s.room,(SELECT t.room FROM sessions t WHERE t.id=s.wake_id)))
FROM subscriptions s `

func loadSubscriptions(ctx context.Context, q sqlQuery, where string, args ...any) ([]Subscription, error) {
	rows, err := q.QueryContext(ctx, subscriptionSelect+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Subscription
	for rows.Next() {
		var sub Subscription
		var wakeKind contract.PrincipalKind
		var wakeID contract.SessionID
		var image string
		var size contract.BoxSizeName
		var host contract.HostName
		var enabled bool
		var every, due, hold, last int64
		if err := rows.Scan(&sub.ID, &sub.Scope, &sub.Room, &sub.Session, &every, &wakeKind, &wakeID, &image, &size, &host, &enabled, &due, &hold, &sub.Failures, &last, &sub.Last, &sub.LastSeq, &sub.Running, &sub.Held); err != nil {
			rows.Close()
			return nil, err
		}
		sub.Period = time.Duration(every) * time.Millisecond
		sub.Every = contract.DurationOf(sub.Period)
		if wakeKind != "" {
			sub.Wake = wakeID
		} else {
			sub.Run = &contract.RunSpec{Image: image, Size: size, Host: host}
		}
		sub.Disabled, sub.DueAt, sub.HoldUntil, sub.LastAt = !enabled, fromMillis(due), fromMillis(hold), fromMillis(last)
		sub.Default = sub.ID == DefaultSubscriptionID(sub.Room)
		out = append(out, sub)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := loadSubscriptionParts(ctx, q, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func loadSubscriptionParts(ctx context.Context, q sqlQuery, sub *Subscription) error {
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_queue WHERE sub=? AND run=''", sub.ID).Scan(&sub.Waiting); err != nil {
		return err
	}
	var args string
	var workflow contract.WorkflowSubscription
	errSpec := q.QueryRowContext(ctx, "SELECT script,args,key,latest,parent,include_own FROM workflow_subscriptions WHERE sub=?", sub.ID).Scan(&workflow.Script, &args, &sub.Key, &sub.Latest, &sub.Parent, &sub.IncludeOwn)
	if errSpec == nil {
		if err := json.Unmarshal([]byte(args), &workflow.Args); err != nil {
			return err
		}
		sub.Workflow, sub.Run = &workflow, nil
	} else if !errors.Is(errSpec, sql.ErrNoRows) {
		return errSpec
	}
	errInbox := q.QueryRowContext(ctx, "SELECT name,key,latest,include_own FROM wf_inbox_subscriptions WHERE sub=?", sub.ID).Scan(&sub.Inbox, &sub.Key, &sub.Latest, &sub.IncludeOwn)
	if errInbox == nil {
		sub.Run = nil
	} else if !errors.Is(errInbox, sql.ErrNoRows) {
		return errInbox
	}
	var err error
	if sub.On, err = listIDs[contract.EventType](ctx, q, "SELECT event_type FROM subscription_events WHERE sub=? ORDER BY event_type", sub.ID); err != nil {
		return err
	}
	if sub.Where, err = listIDs[string](ctx, q, "SELECT clause FROM subscription_where WHERE sub=? ORDER BY pos", sub.ID); err != nil {
		return err
	}
	if sub.Run == nil {
		return nil
	}
	if sub.Run.Command, err = listIDs[string](ctx, q, "SELECT arg FROM subscription_args WHERE sub=? ORDER BY pos", sub.ID); err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, "SELECT path,body FROM subscription_files WHERE sub=? ORDER BY path", sub.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file contract.RunFile
		if err := rows.Scan(&file.Path, &file.Body); err != nil {
			return err
		}
		sub.Run.Files = append(sub.Run.Files, file)
	}
	return rows.Err()
}

// SubscriptionByID finds one subscription.
func (s *Store) SubscriptionByID(ctx context.Context, id contract.SubscriptionID) (Subscription, error) {
	subs, err := loadSubscriptions(ctx, s.Read(), "WHERE s.id=?", id)
	if err != nil {
		return Subscription{}, err
	}
	if len(subs) == 0 {
		return Subscription{}, ErrNotFound
	}
	return subs[0], nil
}

// RoomSubscriptions lists a room's subscriptions, its sessions' included. No room lists the machine's.
func (s *Store) RoomSubscriptions(ctx context.Context, id contract.RoomID) ([]Subscription, error) {
	if id == "" {
		return loadSubscriptions(ctx, s.Read(), "WHERE s.scope='machine' ORDER BY s.id")
	}
	return loadSubscriptions(ctx, s.Read(), "WHERE s.room=? ORDER BY s.id", id)
}

func deleteSubscription(ctx context.Context, tx *sql.Tx, id contract.SubscriptionID) error {
	for _, statement := range []string{
		"DELETE FROM subscription_events WHERE sub=?",
		"DELETE FROM subscription_where WHERE sub=?",
		"DELETE FROM subscription_queue WHERE sub=?",
		"DELETE FROM subscription_args WHERE sub=?",
		"DELETE FROM subscription_files WHERE sub=?",
		"DELETE FROM wf_inbox_subscriptions WHERE sub=?",
		"DELETE FROM subscriptions WHERE id=?",
	} {
		if _, err := tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	return nil
}

// RemoveSubscription deletes a subscription. A Run in progress stops on the next watch.
func (s *Store) RemoveSubscription(ctx context.Context, id contract.SubscriptionID) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return deleteSubscription(ctx, tx, id) })
}

// dropSessionSubscriptions ends what belongs to a closing session or can only wake it.
func dropSessionSubscriptions(ctx context.Context, tx *sql.Tx, session contract.SessionID) error {
	ids, err := listIDs[contract.SubscriptionID](ctx, tx, "SELECT id FROM subscriptions WHERE session=? OR (wake_kind='session' AND wake_id=?)", session, session)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := deleteSubscription(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// SetSubscriptionEnabled turns a subscription on or off. Either way it ends a backoff, so enabling retries a failing Run now.
func (s *Store) SetSubscriptionEnabled(ctx context.Context, id contract.SubscriptionID, enabled bool) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE subscriptions SET enabled=?,hold_until=0 WHERE id=?", enabled, id)
		return err
	})
}

// subscriptionMatches says whether an event fires a subscription. dm marks an event held in a DM, which no
// subscription sees: a delivery to a third session would break the DM.
func subscriptionMatches(sub Subscription, event contract.Event, dm bool) bool {
	if dm || sub.Held || sub.Disabled {
		return false
	}
	if sub.Scope != contract.ScopeMachine && event.Room != sub.Room {
		return false
	}
	kind := event.Body.EventType()
	found := false
	for _, want := range sub.On {
		found = found || want == kind
	}
	if !found {
		return false
	}
	// A change that only keeps a row current has nothing to say, and a Where is checked here, before anything starts.
	waking, hasNews := event.Body.(interface{ Waking() bool })
	if hasNews && !waking.Waking() || !contract.MatchesWhere(sub.Where, event.Body) {
		return false
	}
	if sub.Wake == "" {
		return true
	}
	// A session does not wake on its own events, or a turn's end would start the next turn forever.
	if event.From.Kind == contract.PrincipalSession && event.From.Session == sub.Wake {
		return false
	}
	// The owner already has the pass in its one delivery, on this event or on the github.pr.changed beside it.
	switch body := event.Body.(type) {
	case contract.PrChanged:
		if body.Session == sub.Wake {
			return false
		}
	case contract.IssueChanged:
		if body.Session == sub.Wake {
			return false
		}
	case contract.CIFinished:
		if body.Session == sub.Wake {
			return false
		}
	case interface{ Item() contract.GitHubItem }:
		if body.Item().Session == sub.Wake {
			return false
		}
	}
	_, err := room.RenderDelivery(event.Body)
	return err == nil
}

// DispatchEvents fires subscriptions on up to limit committed events after the cursor, in one write with
// the cursor, so a restart repeats nothing and misses nothing. It returns how many events it read.
func (s *Store) DispatchEvents(ctx context.Context, limit int) (int, error) {
	var cursor, last int64
	if err := s.Read().QueryRowContext(ctx, "SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key=?),0),COALESCE((SELECT MAX(seq) FROM events),0)", subscriptionCursor).Scan(&cursor, &last); err != nil {
		return 0, err
	}
	if cursor == last {
		return 0, nil
	}
	count := 0
	err := s.Write(ctx, func(tx *sql.Tx) error {
		count = 0
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key=?),0),COALESCE((SELECT MAX(seq) FROM events),0)", subscriptionCursor).Scan(&cursor, &last); err != nil {
			return err
		}
		// Deleting a room can take the newest events, and their sequence numbers come back.
		cursor = min(cursor, last)
		subs, err := loadSubscriptions(ctx, tx, "WHERE s.enabled=1 AND EXISTS(SELECT 1 FROM subscription_events e WHERE e.sub=s.id)")
		if err != nil {
			return err
		}
		next := last
		if len(subs) > 0 {
			rows, err := tx.QueryContext(ctx, "SELECT seq,id,at,room,type,from_kind,from_id,body,home IS NOT NULL FROM events WHERE seq>? AND type IN (SELECT e.event_type FROM subscription_events e JOIN subscriptions s ON s.id=e.sub WHERE s.enabled=1) ORDER BY seq LIMIT ?", cursor, limit)
			if err != nil {
				return err
			}
			var events []contract.Event
			var inDM []bool
			for rows.Next() {
				var dm bool
				event, err := scanEvent(rows, &dm)
				if err != nil {
					rows.Close()
					return err
				}
				events, inDM = append(events, event), append(inDM, dm)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for i, event := range events {
				for _, sub := range subs {
					if !subscriptionMatches(sub, event, inDM[i]) {
						continue
					}
					if err := s.fire(ctx, tx, sub, event); err != nil {
						return err
					}
				}
			}
			count = len(events)
			if count == limit {
				next = events[count-1].Seq
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", subscriptionCursor, strconv.FormatInt(next, 10))
		return err
	})
	return count, err
}

// fire wakes a target on an event, or queues the event for a Run of its own. Runs of a subscription go one at a time.
func (s *Store) fire(ctx context.Context, tx *sql.Tx, sub Subscription, event contract.Event) error {
	if sub.Workflow != nil {
		return s.queueWorkflow(ctx, tx, sub, event)
	}
	if sub.Inbox != "" {
		return s.queueInbox(ctx, tx, sub, event)
	}
	// A digest gathers its events for the next tick of its schedule.
	if sub.Period > 0 && len(sub.On) > 0 {
		_, err := tx.ExecContext(ctx, "INSERT INTO subscription_queue(sub,seq) SELECT ?1,?2 WHERE (SELECT count(*) FROM subscription_queue WHERE sub=?1)<?3", sub.ID, event.Seq, maxQueuedRuns)
		return err
	}
	if sub.Wake == "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO subscription_queue(sub,seq) SELECT ?1,?2 WHERE (SELECT count(*) FROM subscription_queue WHERE sub=?1)<?3", sub.ID, event.Seq, maxQueuedRuns); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND due_at=0", event.Time.UnixMilli(), sub.ID)
		return err
	}
	var delivered bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM deliveries WHERE to_kind=? AND to_id=? AND seq=?)", contract.PrincipalSession, sub.Wake, event.Seq).Scan(&delivered); err != nil {
		return err
	}
	if delivered {
		s.wakePending = append(s.wakePending, sub.Wake)
		_, err := tx.ExecContext(ctx, "UPDATE deliveries SET immediate=1 WHERE to_kind='session' AND to_id=? AND seq=?", sub.Wake, event.Seq)
		return err
	}
	reply, err := NoticeReply(ctx, tx, sub.Wake)
	if err != nil {
		return err
	}
	if err := s.InsertDelivery(ctx, tx, event.Seq, event.Body, contract.Delivery{To: wakePrincipal(sub), Surface: contract.SurfaceEngine, Reply: reply, Wake: true}); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE deliveries SET immediate=1 WHERE to_kind='session' AND to_id=? AND seq=?", sub.Wake, event.Seq)
	return err
}

// DueSubscriptions lists what can fire now: due, enabled, past any backoff, with no Run in progress and in a
// room that is neither paused nor going away. A due subscription in a paused room keeps its time, so it fires
// latest when the room resumes.
func (s *Store) DueSubscriptions(ctx context.Context, now time.Time) ([]Subscription, error) {
	subs, err := loadSubscriptions(ctx, s.Read(), "WHERE s.enabled=1 AND s.due_at>0 AND s.due_at<=?1 AND s.hold_until<=?1 ORDER BY s.due_at,s.id", now.UnixMilli())
	if err != nil {
		return nil, err
	}
	var due []Subscription
	for _, sub := range subs {
		if !sub.Held && (!sub.Running || sub.Workflow != nil || sub.Inbox != "") { // a service always runs, and an inbox never does; their schedules only queue events
			due = append(due, sub)
		}
	}
	return due, nil
}

// nextDue is when a subscription that fired at now fires again. Only a schedule has a next time.
func nextDue(sub Subscription, now time.Time) int64 {
	if sub.Period == 0 {
		return 0
	}
	return now.UnixMilli() + sub.Period.Milliseconds()
}

// FireScheduledWake delivers a schedule's wake and moves the schedule. A target that has not yet taken the
// last one gets no second: wakes do not stack up.
func (s *Store) FireScheduledWake(ctx context.Context, sub Subscription, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND enabled=1 AND due_at=?", nextDue(sub, event.Time), sub.ID, millis(sub.DueAt))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var waiting bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM deliveries WHERE to_kind=? AND to_id=? AND seq=? AND state='pending')", contract.PrincipalSession, sub.Wake, sub.LastSeq).Scan(&waiting); err != nil || waiting {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		reply, err := NoticeReply(ctx, tx, sub.Wake)
		if err != nil {
			return err
		}
		if err := s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: wakePrincipal(sub), Surface: contract.SurfaceEngine, Reply: reply, Wake: true}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET immediate=1 WHERE to_kind='session' AND to_id=? AND seq=?", sub.Wake, seq); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE subscriptions SET last_seq=?,last_at=? WHERE id=?", seq, event.Time.UnixMilli(), sub.ID)
		return err
	})
}

// digestListed is how many events a digest renders in full; the rest it counts.
const digestListed = 50

// FireDigest delivers a digest's wake with the events gathered since the last one, and moves the schedule. A tick with
// none delivers nothing, and one whose last digest is still untaken keeps what gathered for the next.
func (s *Store) FireDigest(ctx context.Context, sub Subscription, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND enabled=1 AND due_at=?", nextDue(sub, event.Time), sub.ID, millis(sub.DueAt))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var waiting bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM deliveries WHERE to_kind=? AND to_id=? AND seq=? AND state='pending')", contract.PrincipalSession, sub.Wake, sub.LastSeq).Scan(&waiting); err != nil || waiting {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body FROM subscription_queue q JOIN events e ON e.seq=q.seq WHERE q.sub=? ORDER BY q.seq", sub.ID)
		if err != nil {
			return err
		}
		digest := contract.HookDigest{Subscription: sub.ID}
		for rows.Next() {
			gathered, err := scanEvent(rows)
			if err != nil {
				rows.Close()
				return err
			}
			text, err := room.RenderDelivery(gathered.Body)
			switch {
			case err != nil:
			case len(digest.Events) == digestListed:
				digest.More++
			case gathered.Room != "" && sub.Scope == contract.ScopeMachine:
				digest.Events = append(digest.Events, "In room "+string(gathered.Room)+": "+text)
			default:
				digest.Events = append(digest.Events, text)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM subscription_queue WHERE sub=?", sub.ID); err != nil {
			return err
		}
		if len(digest.Events) == 0 {
			return nil
		}
		event.Body = digest
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		reply, err := NoticeReply(ctx, tx, sub.Wake)
		if err != nil {
			return err
		}
		if err := s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: wakePrincipal(sub), Surface: contract.SurfaceEngine, Reply: reply, Wake: true}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET immediate=1 WHERE to_kind='session' AND to_id=? AND seq=?", sub.Wake, seq); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE subscriptions SET last_seq=?,last_at=? WHERE id=?", seq, event.Time.UnixMilli(), sub.ID)
		return err
	})
}

// BeginRun claims a due subscription for one Run, and returns the event that Run is for, or nil for a schedule's. The unique row
// is what stops two Runs of a subscription overlapping, and the check on due_at is what stops one firing being started twice.
func (s *Store) BeginRun(ctx context.Context, sub Subscription, run HookRun, p *EnginePlacement) (bool, *contract.Event, error) {
	begun := false
	var event *contract.Event
	err := s.Write(ctx, func(tx *sql.Tx) error {
		begun, event = false, nil
		if ok, err := permitsPlacement(ctx, tx, run.Host, p); err != nil || !ok {
			return err
		}
		result, err := tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND enabled=1 AND due_at=?", nextDue(sub, run.StartedAt), sub.ID, millis(sub.DueAt))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		result, err = tx.ExecContext(ctx, "INSERT INTO subscription_runs(id,sub,room,host,size,started_at) VALUES(?,?,?,?,?,?) ON CONFLICT(sub) DO NOTHING", run.ID, run.Subscription, nullText(run.Room), run.Host, run.Size, run.StartedAt.UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if begun = n == 1; err != nil || !begun || sub.Period > 0 {
			return err
		}
		return s.nextQueued(ctx, tx, sub.ID, run.StartedAt, &event)
	})
	return begun, event, err
}

// nextQueued takes the oldest event waiting for a Run, and leaves the subscription due if another waits behind it.
func (s *Store) nextQueued(ctx context.Context, tx *sql.Tx, id contract.SubscriptionID, at time.Time, event **contract.Event) error {
	rows, err := tx.QueryContext(ctx, "SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body FROM subscription_queue q JOIN events e ON e.seq=q.seq WHERE q.sub=? ORDER BY q.seq LIMIT 1", id)
	if err != nil {
		return err
	}
	var found *contract.Event
	if rows.Next() {
		next, err := scanEvent(rows)
		if err != nil {
			rows.Close()
			return err
		}
		found = &next
	}
	err = rows.Err()
	rows.Close()
	if err != nil || found == nil {
		return err
	}
	*event = found
	if _, err := tx.ExecContext(ctx, "DELETE FROM subscription_queue WHERE sub=? AND seq<=?", id, found.Seq); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE subscriptions SET due_at=? WHERE id=? AND EXISTS(SELECT 1 FROM subscription_queue WHERE sub=?)", at.UnixMilli(), id, id)
	return err
}

// ActiveRuns lists the Runs in progress.
func (s *Store) ActiveRuns(ctx context.Context) ([]HookRun, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (HookRun, error) {
		var run HookRun
		var at int64
		if err := rows.Scan(&run.ID, &run.Subscription, &run.Room, &run.Host, &run.Size, &at); err != nil {
			return run, err
		}
		run.StartedAt = time.UnixMilli(at).UTC()
		return run, nil
	}, "SELECT id,sub,COALESCE(room,''),host,size,started_at FROM subscription_runs ORDER BY started_at,id")
}

// HookOutcome is what one Run leaves on its subscription.
type HookOutcome struct {
	Failures  int
	HoldUntil time.Time
	Result    contract.HookResult
}

// FinishRun stores a Run's result and its events in one write. A second call for the same Run does nothing.
func (s *Store) FinishRun(ctx context.Context, run HookRun, outcome HookOutcome, events ...contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM subscription_runs WHERE id=?", run.ID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		at := events[0].Time.UnixMilli()
		if _, err := tx.ExecContext(ctx, "UPDATE subscriptions SET failures=?,hold_until=?,last_at=?,last_result=? WHERE id=?", outcome.Failures, millis(outcome.HoldUntil), at, outcome.Result, run.Subscription); err != nil {
			return err
		}
		for _, event := range events {
			if _, err := s.AppendEvent(tx, event); err != nil {
				return err
			}
		}
		return nil
	})
}

// RoomLimits reads a room's limits. Zero means no limit.
func (s *Store) RoomLimits(ctx context.Context, id contract.RoomID) (contract.RoomLimits, error) {
	var limits contract.RoomLimits
	err := s.Read().QueryRowContext(ctx, "SELECT cpus,mem_bytes FROM rooms WHERE id=?", id).Scan(&limits.CPUs, &limits.MemBytes)
	return limits, err
}
