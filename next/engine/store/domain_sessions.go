package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// SessionReplay returns the response saved for a caller's session start key.
func (s *Store) SessionReplay(ctx context.Context, caller contract.Principal, clientID string) (contract.SessionStartResponse, error) {
	return sessionReplay(ctx, s.read, caller, clientID)
}

func sessionReplay(ctx context.Context, q sqlQuery, caller contract.Principal, clientID string) (contract.SessionStartResponse, error) {
	var response contract.SessionStartResponse
	err := q.QueryRowContext(ctx, "SELECT s.id,s.name,b.id FROM client_replays r JOIN sessions s ON s.id=r.ref JOIN boxes b ON b.session=s.id WHERE r.method=? AND r.caller_kind=? AND r.caller_id=? AND r.client_id=?", contract.MethodSessionStart, caller.Kind, caller.Session, clientID).Scan(&response.Session, &response.Name, &response.Box)
	return response, err
}

func (s *Store) StartSession(ctx context.Context, session Session, parent contract.SessionID, size contract.BoxSizeName, goal string, event, boxEvent contract.Event, reason string, sameHost bool, pinnedHost contract.HostName, clientID string, maxDepth int) (contract.SessionStartResponse, error) {
	response := contract.SessionStartResponse{Session: session.ID, Box: session.Box}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := refuseNewWork(ctx, tx, session.Room); err != nil {
			return err
		}
		if session.TaskDuration != 0 {
			if parent == "" || clientID == "" || goal == "" || session.TaskDuration < time.Millisecond || session.TaskDuration > 24*time.Hour {
				return &TreeError{Message: "a task needs a lead under root, a clientId, a goal and a duration up to 24h"}
			}
			if err := taskAuthority(ctx, tx, session.Room, event.From, parent); err != nil {
				return err
			}
			var previous contract.SessionStartResponse
			err := tx.QueryRowContext(ctx, "SELECT c.lead,s.name,b.id FROM task_cycles c JOIN sessions s ON s.id=c.lead JOIN boxes b ON b.session=c.lead WHERE c.room=? AND c.client_id=?", session.Room, clientID).Scan(&previous.Session, &previous.Name, &previous.Box)
			if err == nil {
				response = previous
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else if clientID != "" {
			previous, err := sessionReplay(ctx, tx, event.From, clientID)
			if err == nil {
				response = previous
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// The service picks the repository before this transaction. Removal may have won the race.
		if session.Repo != "" {
			var listed bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM room_repos WHERE room=? AND repo=?)", session.Room, session.Repo).Scan(&listed); err != nil {
				return err
			}
			if !listed {
				return fmt.Errorf("%w: %s is not listed in this room", ErrRepoNotFound, session.Repo)
			}
		}
		if parent != "" {
			tree, err := loadTree(ctx, tx, session.Room)
			if err != nil {
				return err
			}
			actual, err := tree.ParentFor(event.From, parent)
			if err != nil {
				return &TreeError{Message: err.Error()}
			}
			if actual != parent {
				return &TreeError{Message: "parent changed"}
			}
			if err := checkTaskAdmission(ctx, tx, parent); err != nil {
				return err
			}
			var standing bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM standing_tasks WHERE lead=?)", parent).Scan(&standing); err != nil {
				return err
			}
			if standing {
				return &TreeError{Message: "ongoing task leads cannot have children"}
			}
			if err := checkDepth(tree.Depth(parent)+1, maxDepth); err != nil {
				return err
			}
		}
		if clientID != "" && session.TaskDuration == 0 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO client_replays(method,caller_kind,caller_id,client_id,ref,created_at) VALUES(?,?,?,?,?,?)", contract.MethodSessionStart, event.From.Kind, event.From.Session, clientID, session.ID, event.Time.UnixMilli()); err != nil {
				return err
			}
		}
		var host *contract.HostName
		if pinnedHost != "" {
			host = &pinnedHost
		}
		if sameHost {
			if parent == "" {
				return ErrParentHostAbsent
			}
			var assigned sql.NullString
			if err := tx.QueryRowContext(ctx, "SELECT host FROM boxes WHERE session=?", parent).Scan(&assigned); err != nil {
				return err
			}
			if !assigned.Valid || assigned.String == "" {
				return ErrParentHostAbsent
			}
			name := contract.HostName(assigned.String)
			host = &name
		}
		if parent != "" {
			var state string
			if err := tx.QueryRowContext(ctx, "SELECT state FROM sessions WHERE id=? AND room=?", parent, session.Room).Scan(&state); err != nil {
				return err
			}
			if state == "closing" || state == "closed" {
				return ErrParentClosing
			}
		}
		if session.NewRoomName != "" {
			var taken string
			if err := tx.QueryRowContext(ctx, "SELECT name FROM rooms WHERE name=? COLLATE NOCASE", session.NewRoomName).Scan(&taken); err == nil {
				return &TreeError{Message: "a room named " + taken + " exists already"}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,root_approves,github_writes) VALUES(?,?,?,?,?,?,?)", session.Room, session.NewRoomName, event.Time.UnixMilli(), 0, 0, string(defaultRootApprovals), string(defaultGitHubWrites)); err != nil {
				return err
			}
		}
		if session.Member {
			if err := checkCouncilCaller(ctx, tx, event); err != nil {
				return err
			}
			if err := s.nameLegacyMember(ctx, tx, event); err != nil {
				return err
			}
		}
		var parentID *contract.SessionID
		if parent != "" {
			parentID = &parent
		}
		started, _ := event.Body.(contract.SessionStarted)
		if session.Name == "" {
			var err error
			if session.Name, err = freeName(ctx, tx, session.Room); err != nil {
				return err
			}
			started.Name = session.Name
			event.Body = started
		} else if err := checkNameFree(ctx, tx, session.Room, session.Name); err != nil {
			return err
		}
		response.Name = session.Name
		_, err := tx.ExecContext(ctx, "INSERT INTO sessions(id,room,name,parent,repo,profile,state,goal,created_at,compose,soul) VALUES(?,?,?,?,?,?,?,?,?,?,?)", session.ID, session.Room, session.Name, parentID, session.Repo, session.Profile, "open", goal, event.Time.UnixMilli(), session.Compose, session.Soul)
		if err != nil {
			return err
		}
		var number int64
		if session.TaskDuration != 0 && session.TaskEvery == 0 {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(number),0)+1 FROM goals WHERE room=?", session.Room).Scan(&number); err != nil {
				return err
			}
			at := event.Time.UnixMilli()
			if _, err := tx.ExecContext(ctx, "INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", session.Room, number, session.ID, goal, started.DoneWhen, contract.GoalActive, at, at); err != nil {
				return err
			}
		}
		state, want := contract.BoxPending, WantRun
		if session.TaskDuration != 0 {
			now := time.Now()
			if session.TaskEvery != 0 {
				state, want = contract.BoxStopped, WantStop
				if _, err := tx.ExecContext(ctx, `INSERT INTO task_cycles(lead,room,client_id,started_at,deadline,state) VALUES(?,?,?,0,0,'waiting')`, session.ID, session.Room, clientID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO standing_tasks(lead,cycle,state,every_ms,duration_ms,due_at,goal_text,done_when,brief) VALUES(?,0,'waiting',?,?,?,?,?,?)`, session.ID, session.TaskEvery.Milliseconds(), session.TaskDuration.Milliseconds(), now.Add(session.TaskEvery).UnixMilli(), goal, started.DoneWhen, started.Brief); err != nil {
					return err
				}
				change := boxEvent.Body.(contract.BoxChanged)
				change.To = state
				boxEvent.Body = change
			} else if _, err := tx.ExecContext(ctx, `INSERT INTO task_cycles(lead,room,client_id,goal,started_at,deadline,state) VALUES(?,?,?,?,?,?,'running')`, session.ID, session.Room, clientID, number, now.UnixMilli(), now.Add(session.TaskDuration).UnixMilli()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO task_sessions(session,lead) VALUES(?,?)", session.ID, session.ID); err != nil {
				return err
			}
		} else if parent != "" {
			if _, err := tx.ExecContext(ctx, "INSERT INTO task_sessions(session,lead) SELECT ?,lead FROM task_sessions WHERE session=?", session.ID, parent); err != nil {
				return err
			}
		}
		if session.NewRoomName != "" {
			g := contract.Grant{ID: contract.GrantID("grant_" + string(session.ID)), Kind: contract.GrantHostExec, Room: session.Room, To: contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}, Hosts: []contract.HostName{contract.AllHosts}, By: contract.Principal{Kind: contract.PrincipalEngine}, Created: event.Time}
			if err := s.InsertGrant(tx, g); err != nil {
				return err
			}
			g = contract.Grant{ID: contract.GrantID("grant_ask_" + string(session.ID)), Kind: contract.GrantAskOwner, Room: session.Room, To: g.To, Hosts: []contract.HostName{}, By: g.By, Created: event.Time}
			if err := s.InsertGrant(tx, g); err != nil {
				return err
			}
			if err := insertDefaultSubscription(ctx, tx, session.Room, session.ID, event.Time); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO boxes(id,session,host,image,size,state,want,reason,slice,created_at,updated_at,gpu_gib,agy) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", session.Box, session.ID, host, "", size, state, want, reason, "", event.Time.UnixMilli(), event.Time.UnixMilli(), session.GPU, session.Agy)
		if err != nil {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		reply := contract.ReplyChannel{Kind: contract.ReplyNone}
		if parent != "" && session.TaskDuration == 0 {
			reply = contract.ReplyChannel{Kind: contract.ReplyFinal, Target: contract.Principal{Kind: contract.PrincipalSession, Session: parent}, Home: contract.Conversation{Kind: contract.ConversationFeed}}
		}
		if session.TaskEvery == 0 && (goal != "" || started.Brief != "") {
			err = s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}, Surface: contract.SurfaceSession, Reply: reply, Wake: true})
			if err != nil {
				return err
			}
		}
		if host != nil {
			body := boxEvent.Body.(contract.BoxChanged)
			body.Host = *host
			boxEvent.Body = body
		}
		_, err = s.AppendEvent(tx, boxEvent)
		return err
	})
	return response, err
}

// CloseSession ends a session and hands what its list owes to the parent, in one write.
func (s *Store) CloseSession(ctx context.Context, id contract.SessionID, event contract.Event) error {
	var turns []contract.TurnID
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		turns, err = listIDs[contract.TurnID](ctx, tx, "SELECT id FROM turns WHERE session=? AND ended_at IS NULL", id)
		if err != nil {
			return err
		}
		held, err := s.responsibilities(ctx, tx, []contract.SessionID{id}, nil) // A terminal ends with the box, so it needs no asking.
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "UPDATE sessions SET state='closed',closed_at=? WHERE id=? AND closed_at IS NULL", event.Time.UnixMilli(), id)
		if err := noRows(result, err, sql.ErrNoRows); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE turns SET ended_at=?,outcome=? WHERE session=? AND ended_at IS NULL", event.Time.UnixMilli(), contract.TurnClosed, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM runtime_checkpoints WHERE session=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_conversations WHERE session=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_handoffs WHERE session=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_conversations WHERE session=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM model_retry_inputs WHERE session=?", id); err != nil {
			return err
		}
		// A closed session answers nobody, and the session that closed it is told of the close.
		if _, err := tx.ExecContext(ctx, "DELETE FROM replies_owed WHERE session=?", id); err != nil {
			return err
		}
		for _, table := range []string{"pr_owners", "issue_owners"} {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET session=(SELECT parent FROM sessions WHERE id=?) WHERE session=? AND EXISTS (SELECT 1 FROM sessions WHERE id=? AND parent IS NOT NULL)", id, id, id); err != nil {
				return err
			}
		}
		if err := dropSessionSubscriptions(ctx, tx, id); err != nil {
			return err
		}
		var parent contract.SessionID
		var parentClosing bool
		var name, reason string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(s.parent,''),COALESCE(p.state='closing',0),s.name,s.close_reason FROM sessions s LEFT JOIN sessions p ON p.id=s.parent WHERE s.id=?", id).Scan(&parent, &parentClosing, &name, &reason); err != nil {
			return err
		}
		body, ok := event.Body.(contract.SessionClosed)
		if ok && parent != "" {
			body.Handed, _ = held[id].splitClose()
			// Whoever closed the session saw what was left. The engine's own close says so.
			if reason != "" {
				steps, err := readTodo(ctx, tx, id)
				if err != nil {
					return err
				}
				body.Unfinished = room.Unfinished(steps)
			}
			event.Body = body
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		if parent != "" {
			if err := s.dropUndelivered(ctx, tx, id, event.Room, event.Time); err != nil {
				return err
			}
		}
		if parentClosing || len(body.Handed)+len(body.Unfinished) == 0 {
			return nil
		}
		return s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: parent}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
	})
	if err == nil {
		for _, turn := range turns {
			s.stamped.Delete(turn)
			s.logged.Delete(turn)
		}
	}
	return err
}

func (s *Store) Session(ctx context.Context, id contract.SessionID) (Session, error) {
	return readSession(ctx, s.Read(), id)
}

func readSession(ctx context.Context, q sqlQuery, id contract.SessionID) (Session, error) {
	var session Session
	err := q.QueryRowContext(ctx, "SELECT s.id,s.room,s.name,s.repo,s.profile,b.id,s.close_reason,s.compose,s.parent IS NULL,s.state='closing',s.cleared_at,COALESCE((SELECT id FROM turns WHERE session=s.id AND ended_at IS NULL),''),s.handoff,EXISTS(SELECT 1 FROM standing_tasks WHERE lead=s.id) FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.id=? AND s.closed_at IS NULL", id).Scan(&session.ID, &session.Room, &session.Name, &session.Repo, &session.Profile, &session.Box, &session.CloseReason, &session.Compose, &session.Root, &session.Closing, &session.ClearedAt, &session.Turn, &session.HandoffGen, &session.Standing)
	session.Handoff = session.HandoffGen > 0
	return session, err
}

// ClearSession marks an open, idle session to start a fresh harness conversation on its next turn
// and records the session.cleared event in the same transaction.
func (s *Store) ClearSession(ctx context.Context, session contract.SessionID, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx, "SELECT state FROM sessions WHERE id=? AND closed_at IS NULL", session).Scan(&state)
		if err != nil {
			return err
		}
		if state != "open" {
			return ErrSessionClosing
		}
		var running bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM turns WHERE session=? AND ended_at IS NULL)", session).Scan(&running); err != nil {
			return err
		}
		if running {
			return ErrTurnRunning
		}
		// A future turn must not send its answer to an old Discord destination.
		// Retire previously taken messages, not new ones still waiting for a turn.
		if _, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='read'
 WHERE to_kind='session' AND to_id=? AND state='pending' AND surface='discord' AND (taken_at<>0 OR wake=0)`, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_receipts WHERE session=?1 AND EXISTS
 (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=?1 AND seq=conversation_receipts.seq AND surface='discord')`, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model_retry_at=0,model_retries=0 WHERE id=? AND model_retry_at>0`, session); err != nil {
			return err
		}
		if err := nextModelRetry(ctx, tx, session); err != nil {
			return err
		}
		// A completed, silent turn waiting on a job can also owe a Discord reply.
		if _, err := tx.ExecContext(ctx, `UPDATE replies_owed SET replies=(
 SELECT json_group_array(json(value)) FROM json_each(CAST(replies AS TEXT)) WHERE json_extract(value,'$.home.kind') IS NOT 'discord')
 WHERE session=?1; DELETE FROM replies_owed WHERE session=?1 AND replies='[]'`, session); err != nil {
			return err
		}
		// A failed attempt can still owe a reply. Keep the delivery and its
		// routing intact, but never deliver its acknowledged contents again.
		if _, err := tx.ExecContext(ctx, `UPDATE conversation_receipts SET generation=? WHERE session=?`, clearedReceipt, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM loaded_skills WHERE session=?", session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_checkpoints WHERE session=?`, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_handoffs WHERE session=?", session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_conversations WHERE session=?", session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET cleared_at=? WHERE id=?", event.Time.UnixMilli(), session); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		s.wakePending = append(s.wakePending, session)
		return err
	})
}

// TurnCleared reports whether turn was dispatched with a pending clear.
func (s *Store) TurnCleared(ctx context.Context, turn contract.TurnID) (bool, error) {
	var cleared int64
	err := s.Read().QueryRowContext(ctx, "SELECT cleared_at FROM turns WHERE id=?", turn).Scan(&cleared)
	return cleared > 0, err
}

// PendingClearedAt returns the session's pending clear timestamp if cleared after its latest turn.
func (s *Store) PendingClearedAt(ctx context.Context, session contract.SessionID) (*time.Time, error) {
	var cleared int64
	err := s.Read().QueryRowContext(ctx, "SELECT cleared_at FROM sessions WHERE id=?", session).Scan(&cleared)
	if err != nil {
		return nil, err
	}
	if cleared == 0 {
		return nil, nil
	}
	t := time.UnixMilli(cleared).UTC()
	return &t, nil
}

// RoomByName finds the open room with this name. Another letter case counts when only one room fits.
func (s *Store) RoomByName(ctx context.Context, name contract.RoomName) (contract.RoomID, error) {
	var id contract.RoomID
	var exact bool
	var fits int
	err := s.Read().QueryRowContext(ctx, "SELECT id,name=?1,COUNT(*) OVER () FROM rooms WHERE name=?1 COLLATE NOCASE AND state='open' ORDER BY name=?1 DESC LIMIT 1", name).Scan(&id, &exact, &fits)
	if err == nil && !exact && fits > 1 {
		return "", ErrNotFound
	}
	return id, err
}

// HadName reports whether a session of the room has this name or had it before a rename, and is open or closed after since.
func (s *Store) HadName(ctx context.Context, room contract.RoomID, name string, since time.Time) (had bool, err error) {
	err = s.Read().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE room=?1 AND ?2 COLLATE NOCASE IN (replace(name,' ','-'),replace(old_name,' ','-')) AND (closed_at IS NULL OR closed_at>?3))", room, contract.MentionName(name), since.UnixMilli()).Scan(&had)
	return had, err
}

// SessionByName finds the open session a name reaches, in any letter case: the one that has the name now, else the one that
// had it before a rename.
func (s *Store) SessionByName(ctx context.Context, room contract.RoomID, name string) (Session, error) {
	var session Session
	if strings.EqualFold(name, "root") || strings.EqualFold(name, "council") {
		var member contract.SessionID
		if err := s.Read().QueryRowContext(ctx, "SELECT COALESCE("+pickMember("?")+",'')", room).Scan(&member); err != nil {
			return session, err
		}
		return s.Session(ctx, member)
	}
	err := s.Read().QueryRowContext(ctx, "SELECT s.id,s.room,s.name,s.repo,s.profile,b.id FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.room=?1 AND s.closed_at IS NULL AND ?2!='' AND ?2 COLLATE NOCASE IN (replace(s.name,' ','-'),replace(s.old_name,' ','-')) ORDER BY replace(s.name,' ','-')=?2 DESC,replace(s.name,' ','-')=?2 COLLATE NOCASE DESC,s.created_at DESC LIMIT 1", room, contract.MentionName(name)).Scan(&session.ID, &session.Room, &session.Name, &session.Repo, &session.Profile, &session.Box)
	return session, err
}

// SessionHasTurns reports whether a box ever ran a turn for the session. A session without turns has no work to archive.
func (s *Store) SessionHasTurns(ctx context.Context, session contract.SessionID) (bool, error) {
	var has bool
	err := s.Read().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM turns WHERE session=?)", session).Scan(&has)
	return has, err
}

// SessionHasChildren reports whether the session ever started a child, closed or not.
func (s *Store) SessionHasChildren(ctx context.Context, session contract.SessionID) (bool, error) {
	var has bool
	err := s.Read().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE parent=?)", session).Scan(&has)
	return has, err
}
