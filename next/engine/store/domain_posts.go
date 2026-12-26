package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// InsertDelivery adds a delivery within the active store write transaction.
func (s *Store) InsertDelivery(ctx context.Context, tx *sql.Tx, seq int64, body contract.EventBody, d contract.Delivery) error {
	if _, err := room.RenderDelivery(body); err != nil {
		return err
	}
	home := string(d.Reply.Home.Kind)
	if d.Reply.Home.Kind == contract.ConversationDiscord {
		home = string(contract.ConversationDiscord) + ":" + d.Reply.Home.Channel
	}
	if d.Reply.Home.Kind == contract.ConversationDM {
		home += ":" + string(d.Reply.Home.Session)
	}
	// Keep late results as history. They do not restart a dedicated task box.
	if d.Wake && d.To.Kind == contract.PrincipalSession {
		if err := checkTaskAdmission(ctx, tx, d.To.Session); errors.Is(err, ErrTaskEnded) {
			d.Wake = false
		} else if err != nil {
			return err
		}
	}
	// Persist urgency at the trusted boundary, never from input text.
	var immediate bool
	if err := tx.QueryRowContext(ctx, "SELECT from_kind='owner' AND type='post.created' FROM events WHERE seq=?", seq).Scan(&immediate); err != nil {
		return err
	}
	if !immediate {
		// A workflow worker may need an answer before it finishes. Its post is a self-delivery, even at root.
		post, isPost := body.(contract.PostCreated)
		worker := post.Via != nil && post.Via.Run != "" && post.Via.Node != ""
		switch body := body.(type) {
		case contract.DiscordMessage:
			immediate = true
		case contract.PostCreated, contract.TurnEnded:
			// A final message that names someone is a message to them. A plain result stays in the batch.
			if !isPost && !d.Named {
				break
			}
			// Non-null common parents identify siblings. Members run the whole
			// room, so what one writes to anyone else in it is immediate too.
			if err := tx.QueryRowContext(ctx, `WITH RECURSIVE ancestors(id) AS (
 SELECT parent FROM sessions WHERE id=?1 AND parent IS NOT NULL
 UNION SELECT s.parent FROM sessions s JOIN ancestors a ON s.id=a.id WHERE s.parent IS NOT NULL)
 SELECT EXISTS (SELECT 1 FROM events e JOIN sessions sender ON sender.id=e.from_id
 JOIN sessions recipient ON recipient.id=?1
 JOIN rooms sr ON sr.id=sender.room JOIN rooms rr ON rr.id=recipient.room
 WHERE e.seq=?2 AND e.from_kind='session' AND sender.state='open' AND sender.closed_at IS NULL
 AND recipient.state='open' AND recipient.closed_at IS NULL AND sr.state!='deleting' AND rr.state!='deleting'
 AND ((sender.room=recipient.room AND (sender.id IN (SELECT id FROM ancestors) OR (sender.parent IS NULL AND sender.id!=recipient.id)
 OR (?3 AND sender.id=recipient.id)
 OR (sender.parent IS NOT NULL AND sender.parent=recipient.parent)))
 OR (sender.room!=recipient.room AND sender.parent IS NULL AND recipient.parent IS NULL)))`, d.To.Session, seq, worker).Scan(&immediate); err != nil {
				return err
			}
		case contract.ShellJobEnded:
			if body.Session == d.To.Session {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events e JOIN shell_jobs j ON j.session=e.from_id AND j.job=? WHERE e.seq=? AND e.from_kind='session' AND e.from_id=?)`, body.Job, seq, d.To.Session).Scan(&immediate); err != nil {
					return err
				}
			}
		case contract.QuestionAnswered:
			if body.Session == d.To.Session {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM questions q JOIN events e ON e.seq=? WHERE q.id=? AND q.session=? AND q.state='answered' AND e.from_kind IN ('owner','engine'))`, seq, body.ID, d.To.Session).Scan(&immediate); err != nil {
					return err
				}
			}
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO deliveries(to_kind,to_id,seq,surface,reply_kind,reply_target_kind,reply_target_id,reply_home,reply_to,wake,state,meant_for,meant_why,immediate) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)", d.To.Kind, d.To.Session, seq, d.Surface, d.Reply.Kind, d.Reply.Target.Kind, d.Reply.Target.Session, home, d.Reply.ReplyTo, d.Wake, "pending", nullText(d.MeantFor), d.Why, immediate)
	if err != nil {
		return err
	}
	if d.Wake && d.To.Kind == contract.PrincipalSession {
		_, err = tx.ExecContext(ctx, `UPDATE boxes SET want='run' WHERE session=? AND want='stop' AND EXISTS (SELECT 1 FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.id=boxes.session AND r.paused_at IS NULL)`, d.To.Session)
		if err != nil {
			return err
		}
	}
	if d.To.Kind == contract.PrincipalSession {
		// Somebody else wrote, so Dyna may nudge the session again.
		if _, err := tx.ExecContext(ctx, "UPDATE todos SET nudges=0 WHERE session=?1 AND nudges>0 AND (SELECT from_kind!='engine' AND from_id!=?1 FROM events WHERE seq=?2)", d.To.Session, seq); err != nil {
			return err
		}
		s.wakePending = append(s.wakePending, d.To.Session)
	}
	return err
}

func (s *Store) Post(ctx context.Context, event contract.Event, deliveries []contract.Delivery) (int64, error) {
	_, seq, err := s.PostOnce(ctx, event, deliveries, nil)
	return seq, err
}

const postByClientID = "SELECT seq,id FROM events WHERE room=? AND from_kind=? AND from_id=? AND client_id=?"

// PostByClientID returns the post this author already made in the room with this client ID, if any.
func (s *Store) PostByClientID(ctx context.Context, room contract.RoomID, from contract.Principal, clientID string) (contract.EventID, int64, bool, error) {
	var id contract.EventID
	var seq int64
	err := s.Read().QueryRowContext(ctx, postByClientID, room, from.Kind, from.Session, clientID).Scan(&seq, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	return id, seq, err == nil, err
}

// PostBySession returns the last post a session made with this client ID in any room, if any.
func (s *Store) PostBySession(ctx context.Context, from contract.SessionID, clientID string) (contract.EventID, int64, bool, error) {
	var id contract.EventID
	var seq int64
	err := s.Read().QueryRowContext(ctx, "SELECT seq,id FROM events WHERE room IN (SELECT id FROM rooms) AND from_kind=? AND from_id=? AND client_id=? ORDER BY seq DESC LIMIT 1", contract.PrincipalSession, from, clientID).Scan(&seq, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	return id, seq, err == nil, err
}

// NewPost is a post to append, with whom it goes to and which of them only a group mention reached.
type NewPost struct {
	Event      contract.Event
	Deliveries []contract.Delivery
	GroupOnly  map[contract.SessionID]bool
}

// PostAll appends posts together or not at all, each as PostOnce does, and returns the last one.
func (s *Store) PostAll(ctx context.Context, posts []NewPost) (id contract.EventID, seq int64, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		for _, post := range posts {
			if id, seq, err = s.postIn(ctx, tx, post.Event, post.Deliveries, post.GroupOnly, ""); err != nil {
				return err
			}
		}
		return nil
	})
	return id, seq, err
}

// PostOnce appends a post. When the same author already posted the same client ID in the room, it appends
// nothing and returns that first post.
func (s *Store) PostOnce(ctx context.Context, event contract.Event, deliveries []contract.Delivery, groupOnly map[contract.SessionID]bool) (contract.EventID, int64, error) {
	return s.postOnce(ctx, event, deliveries, groupOnly, "")
}

// PostWorkflowInput commits an agent post only while the attempt still owns
// its node. A forced stop and the wake it would otherwise send are serialized.
func (s *Store) PostWorkflowInput(ctx context.Context, event contract.Event, delivery contract.Delivery, attempt contract.AgentID) error {
	_, _, err := s.postOnce(ctx, event, []contract.Delivery{delivery}, nil, attempt)
	return err
}

func (s *Store) postOnce(ctx context.Context, event contract.Event, deliveries []contract.Delivery, groupOnly map[contract.SessionID]bool, attempt contract.AgentID) (id contract.EventID, seq int64, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		id, seq, err = s.postIn(ctx, tx, event, deliveries, groupOnly, attempt)
		return err
	})
	return id, seq, err
}

func (s *Store) postIn(ctx context.Context, tx *sql.Tx, event contract.Event, deliveries []contract.Delivery, groupOnly map[contract.SessionID]bool, attempt contract.AgentID) (id contract.EventID, seq int64, err error) {
	id = event.ID
	if post, ok := event.Body.(contract.PostCreated); ok && post.ClientID != "" {
		err = tx.QueryRowContext(ctx, postByClientID, event.Room, event.From.Kind, event.From.Session, post.ClientID).Scan(&seq, &id)
		if err == nil {
			return id, seq, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return id, seq, err
		}
	}
	if attempt != "" {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents a JOIN wf_nodes n ON n.run=a.run AND n.key=a.node AND n.agent=a.id
                WHERE a.id=? AND a.session=? AND a.state='running' AND n.state='running'`, attempt, event.From.Session).Scan(&one); err != nil {
			return id, seq, err
		}
	}
	if err := refuseNewWork(ctx, tx, event.Room); err != nil {
		return id, seq, err
	}
	post, isPost := event.Body.(contract.PostCreated)
	var crossRoom bool
	var outgoing *contract.Event
	if event.From.Kind == contract.PrincipalSession {
		var sourceRoom contract.RoomID
		if err := tx.QueryRowContext(ctx, "SELECT room FROM sessions WHERE id=?", event.From.Session).Scan(&sourceRoom); err != nil {
			return id, seq, err
		}
		crossRoom = sourceRoom != event.Room
	}
	if post, ok := event.Body.(contract.PostCreated); ok && crossRoom {
		var sourceRoom contract.RoomID
		var sourceName contract.RoomName
		var sessionName string
		var parent sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT s.room,r.name,s.name,s.parent FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.id=? AND s.closed_at IS NULL AND r.state='open'`, event.From.Session).Scan(&sourceRoom, &sourceName, &sessionName, &parent)
		if err != nil {
			return id, seq, err
		}
		refused := &ChainError{Message: "only a member of the council posts to another room, and only plain text, with no reply or attachment"}
		if len(deliveries) != 1 {
			return id, seq, refused
		}
		var target contract.SessionID
		if err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE room=? AND parent IS NULL AND closed_at IS NULL ORDER BY id=? DESC LIMIT 1`, event.Room, deliveries[0].To.Session).Scan(&target); err != nil {
			return id, seq, err
		}
		if event.From.Kind != contract.PrincipalSession || parent.Valid || sourceRoom == event.Room || deliveries[0].To.Session != target || deliveries[0].To.Kind != contract.PrincipalSession || deliveries[0].Surface != contract.SurfaceFeed || deliveries[0].Reply.Kind != contract.ReplyPost || len(post.Mentions) != 1 || post.Mentions[0] != deliveries[0].To || post.Home.Kind != contract.ConversationFeed || post.Home.Session != "" || post.ReplyTo != "" || len(post.Attachments) != 0 || strings.TrimSpace(post.Text) == "" {
			return id, seq, refused
		}
		var targetName contract.RoomName
		if err := tx.QueryRowContext(ctx, "SELECT name FROM rooms WHERE id=? AND state='open'", event.Room).Scan(&targetName); err != nil {
			return id, seq, err
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return id, seq, err
		}
		outgoing = &contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(random[:])), Time: event.Time, Room: sourceRoom, From: event.From,
			Body: contract.PostSent{Text: post.Text, Target: contract.PostSource{Room: event.Room, RoomName: targetName, SessionName: "root"}}}
		post.Source = &contract.PostSource{Room: sourceRoom, RoomName: sourceName, SessionName: sessionName}
		event.Body = post
	} else {
		if post, ok := event.Body.(contract.PostCreated); ok && post.Source != nil {
			return id, seq, &ChainError{Message: "invalid cross-room source"}
		}
		if err := routePost(ctx, tx, event.From, deliveries); err != nil {
			return id, seq, err
		}
	}
	skipped := make(map[contract.Principal]bool)
	for _, delivery := range deliveries {
		if delivery.To.Kind != contract.PrincipalSession {
			continue
		}
		var open bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.id=? AND s.closed_at IS NULL AND b.want NOT IN ('close','discard'))", delivery.To.Session).Scan(&open); err != nil {
			return id, seq, err
		}
		// An owner's @everyone requests final replies, but ended tasks
		// still drop out unless also addressed individually.
		admission := checkTaskAdmission(ctx, tx, delivery.To.Session)
		if errors.Is(admission, ErrTaskEnded) && isPost && delivery.Surface == contract.SurfaceFeed && (delivery.Reply.Kind == contract.ReplyNone || groupOnly[delivery.To.Session]) {
			skipped[delivery.To] = true
			continue
		}
		if !open {
			return id, seq, ErrSessionClosing
		}
		if admission != nil {
			return id, seq, admission
		}
	}
	if len(skipped) > 0 {
		deliveries = slices.DeleteFunc(deliveries, func(d contract.Delivery) bool { return skipped[d.To] })
		post.Mentions = slices.DeleteFunc(post.Mentions, func(p contract.Principal) bool { return skipped[p] })
		event.Body = post
	}
	if post, ok := event.Body.(contract.PostCreated); ok && event.From.Kind == contract.PrincipalSession {
		err := tx.QueryRowContext(ctx, "SELECT id FROM turns WHERE session=? AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1", event.From.Session).Scan(&post.Turn)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return id, seq, err
		}
		event.Body = post
	}
	seq, err = s.AppendEvent(tx, event)
	if err != nil {
		return id, seq, err
	}
	if outgoing != nil {
		if _, err := s.AppendEvent(tx, *outgoing); err != nil {
			return id, seq, err
		}
	}
	if post, ok := event.Body.(contract.PostCreated); ok {
		for _, file := range post.Attachments {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO event_files(seq,sha256,media) VALUES(?,?,?)", seq, file.SHA256, file.Media); err != nil {
				return id, seq, err
			}
		}
	}
	for _, delivery := range deliveries {
		if err := s.InsertDelivery(ctx, tx, seq, event.Body, delivery); err != nil {
			return id, seq, err
		}
	}
	return id, seq, nil
}
