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
		switch body := body.(type) {
		case contract.DiscordMessage:
			immediate = true
		case contract.PostCreated:
			// A workflow worker may need an answer before it finishes. Its post is a self-delivery, even at root.
			worker := body.Via != nil && body.Via.Run != "" && body.Via.Node != ""
			// Non-null common parents identify siblings. Roots are siblings
			// only across rooms, never merely because both parent fields are null.
			if err := tx.QueryRowContext(ctx, `WITH RECURSIVE ancestors(id) AS (
 SELECT parent FROM sessions WHERE id=?1 AND parent IS NOT NULL
 UNION SELECT s.parent FROM sessions s JOIN ancestors a ON s.id=a.id WHERE s.parent IS NOT NULL)
 SELECT EXISTS (SELECT 1 FROM events e JOIN sessions sender ON sender.id=e.from_id
 JOIN sessions recipient ON recipient.id=?1
 JOIN rooms sr ON sr.id=sender.room JOIN rooms rr ON rr.id=recipient.room
 WHERE e.seq=?2 AND e.from_kind='session' AND sender.state='open' AND sender.closed_at IS NULL
 AND recipient.state='open' AND recipient.closed_at IS NULL AND sr.state!='deleting' AND rr.state!='deleting'
 AND ((sender.room=recipient.room AND (sender.id IN (SELECT id FROM ancestors)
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
		s.wakePending = append(s.wakePending, d.To.Session)
	}
	return err
}

func (s *Store) Post(ctx context.Context, event contract.Event, deliveries []contract.Delivery) (int64, error) {
	_, seq, err := s.PostOnce(ctx, event, deliveries, "", "")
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

// PostOnce appends a post. When the same author already posted the same client ID in the room, it appends
// nothing and returns that first post.
func (s *Store) PostOnce(ctx context.Context, event contract.Event, deliveries []contract.Delivery, visualUpdate, visualReply contract.EventID) (contract.EventID, int64, error) {
	return s.postOnce(ctx, event, deliveries, visualUpdate, visualReply, "")
}

// PostWorkflowInput commits an agent post only while the attempt still owns
// its node. A forced stop and the wake it would otherwise send are serialized.
func (s *Store) PostWorkflowInput(ctx context.Context, event contract.Event, delivery contract.Delivery, attempt contract.AgentID) error {
	_, _, err := s.postOnce(ctx, event, []contract.Delivery{delivery}, "", "", attempt)
	return err
}

func (s *Store) postOnce(ctx context.Context, event contract.Event, deliveries []contract.Delivery, visualUpdate, visualReply contract.EventID, attempt contract.AgentID) (contract.EventID, int64, error) {
	var seq int64
	id := event.ID
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		if post, ok := event.Body.(contract.PostCreated); ok && post.ClientID != "" {
			err = tx.QueryRowContext(ctx, postByClientID, event.Room, event.From.Kind, event.From.Session, post.ClientID).Scan(&seq, &id)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if attempt != "" {
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents a JOIN wf_nodes n ON n.run=a.run AND n.key=a.node AND n.agent=a.id
                WHERE a.id=? AND a.session=? AND a.state='running' AND n.state='running'`, attempt, event.From.Session).Scan(&one); err != nil {
				return err
			}
		}
		if err := refuseNewWork(ctx, tx, event.Room); err != nil {
			return err
		}
		if visualReply != "" {
			var visualID contract.EventID
			var version, current int
			var authorKind contract.PrincipalKind
			var author contract.SessionID
			err := tx.QueryRowContext(ctx, `SELECT json_extract(a.value,'$.visual.id'), json_extract(a.value,'$.visual.version')
				FROM events e, json_each(e.body,'$.attachments') a
				WHERE e.id=? AND e.room=? AND e.type='post.created' AND json_type(a.value,'$.visual')='object'`, visualReply, event.Room).Scan(&visualID, &version)
			if err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT version,author_kind,author_id FROM visuals WHERE id=? AND room=?", visualID, event.Room).Scan(&current, &authorKind, &author); err != nil {
				return err
			}
			if version != current {
				var latest contract.EventID
				var seq int64
				err := tx.QueryRowContext(ctx, `SELECT e.id, e.seq FROM events e, json_each(e.body,'$.attachments') a
					WHERE e.room=? AND e.type='post.created' AND json_extract(a.value,'$.visual.id')=? AND json_extract(a.value,'$.visual.version')=?
					ORDER BY e.seq DESC LIMIT 1`, event.Room, visualID, current).Scan(&latest, &seq)
				if err != nil {
					return err
				}
				return &VisualSupersededError{Event: latest, Version: current, Seq: seq}
			}
			if authorKind != contract.PrincipalSession || author == "" {
				return ErrVisualNoAuthor
			}
			post := event.Body.(contract.PostCreated)
			target := contract.Principal{Kind: contract.PrincipalSession, Session: author}
			post.Mentions = []contract.Principal{target}
			post.ReplyTo = visualReply
			event.Body = post
			deliveries = []contract.Delivery{{To: target, Surface: contract.SurfaceCard, Wake: true,
				Reply: contract.ReplyChannel{Kind: contract.ReplyFinal, Target: event.From, Home: post.Home, ReplyTo: visualReply}}}
		}
		post, isPost := event.Body.(contract.PostCreated)
		if isPost {
			for i := range post.Attachments {
				v := post.Attachments[i].Visual
				if v == nil {
					continue
				}
				v.ID, v.Version = event.ID, 1
				if visualUpdate != "" {
					v.ID = visualUpdate
					var room, kind, author string
					if err := tx.QueryRowContext(ctx, "SELECT room,author_kind,author_id,version FROM visuals WHERE id=?", v.ID).Scan(&room, &kind, &author, &v.Version); err != nil {
						return err
					}
					if room != string(event.Room) || (event.From.Kind != contract.PrincipalOwner && (kind != string(event.From.Kind) || author != string(event.From.Session))) {
						return ErrVisualForbidden
					}
					v.Version++
					if _, err := tx.ExecContext(ctx, "UPDATE visuals SET version=? WHERE id=?", v.Version, v.ID); err != nil {
						return err
					}
				} else {
					if _, err := tx.ExecContext(ctx, "INSERT INTO visuals(id,room,author_kind,author_id,version) VALUES(?,?,?,?,1)", v.ID, event.Room, event.From.Kind, event.From.Session); err != nil {
						return err
					}
				}
			}
			event.Body = post
		}
		var crossRoom bool
		var outgoing *contract.Event
		if event.From.Kind == contract.PrincipalSession {
			var sourceRoom contract.RoomID
			if err := tx.QueryRowContext(ctx, "SELECT room FROM sessions WHERE id=?", event.From.Session).Scan(&sourceRoom); err != nil {
				return err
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
				return err
			}
			var target contract.SessionID
			if err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE room=? AND parent IS NULL AND closed_at IS NULL`, event.Room).Scan(&target); err != nil {
				return err
			}
			if event.From.Kind != contract.PrincipalSession || parent.Valid || sourceRoom == event.Room || len(deliveries) != 1 || deliveries[0].To.Session != target || deliveries[0].To.Kind != contract.PrincipalSession || deliveries[0].Surface != contract.SurfaceFeed || deliveries[0].Reply.Kind != contract.ReplyPost || len(post.Mentions) != 1 || post.Mentions[0] != deliveries[0].To || post.Home.Kind != contract.ConversationFeed || post.Home.Session != "" || post.ReplyTo != "" || len(post.Attachments) != 0 || strings.TrimSpace(post.Text) == "" || visualUpdate != "" || visualReply != "" {
				return &ChainError{Message: "only a room's root posts to another room: one plain-text post in that room's feed that mentions only its root, with no reply, visual or attachment"}
			}
			var targetName contract.RoomName
			if err := tx.QueryRowContext(ctx, "SELECT name FROM rooms WHERE id=? AND state='open'", event.Room).Scan(&targetName); err != nil {
				return err
			}
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return err
			}
			outgoing = &contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(id[:])), Time: event.Time, Room: sourceRoom, From: event.From,
				Body: contract.PostSent{Text: post.Text, Target: contract.PostSource{Room: event.Room, RoomName: targetName, SessionName: "root"}}}
			post.Source = &contract.PostSource{Room: sourceRoom, RoomName: sourceName, SessionName: sessionName}
			event.Body = post
		} else {
			if post, ok := event.Body.(contract.PostCreated); ok && post.Source != nil {
				return &ChainError{Message: "invalid cross-room source"}
			}
			if err := routePost(ctx, tx, event.From, deliveries); err != nil {
				return err
			}
		}
		skipped := make(map[contract.Principal]bool)
		for _, delivery := range deliveries {
			if delivery.To.Kind != contract.PrincipalSession {
				continue
			}
			var open bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.id=? AND s.closed_at IS NULL AND b.want NOT IN ('close','discard'))", delivery.To.Session).Scan(&open); err != nil {
				return err
			}
			// On the feed, Tree.Deliveries gives ReplyNone to group members
			// unless they were also explicitly addressed. Keep explicit errors.
			admission := checkTaskAdmission(ctx, tx, delivery.To.Session)
			if errors.Is(admission, ErrTaskEnded) && isPost && delivery.Surface == contract.SurfaceFeed && delivery.Reply.Kind == contract.ReplyNone {
				skipped[delivery.To] = true
				continue
			}
			if !open {
				return ErrSessionClosing
			}
			if admission != nil {
				return admission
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
				return err
			}
			event.Body = post
		}
		seq, err = s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		if outgoing != nil {
			if _, err := s.AppendEvent(tx, *outgoing); err != nil {
				return err
			}
		}
		if post, ok := event.Body.(contract.PostCreated); ok {
			for _, file := range post.Attachments {
				if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO event_files(seq,sha256,media) VALUES(?,?,?)", seq, file.SHA256, file.Media); err != nil {
					return err
				}
				if file.Visual != nil {
					refs := []string{file.Visual.Banner, file.Visual.Thumbnail}
					for _, shot := range file.Visual.Shots {
						refs = append(refs, shot.File)
					}
					for _, ref := range refs {
						if ref != "" {
							if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO event_files(seq,sha256,media) VALUES(?,?,?)", seq, ref, "image/webp"); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		for _, delivery := range deliveries {
			if err := s.InsertDelivery(ctx, tx, seq, event.Body, delivery); err != nil {
				return err
			}
		}
		return nil
	})
	return id, seq, err
}
