package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

type RoomListItem struct {
	Room      contract.RoomID
	Operation contract.OpID
	Question  contract.QuestionID
	Session   contract.SessionID
	Name      string
	Turn      contract.TurnID
}

func (s *Store) RoomList(ctx context.Context) (contract.RoomListResponse, []RoomListItem, error) {
	var seq int64
	if err := s.Read().QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM events").Scan(&seq); err != nil {
		return contract.RoomListResponse{}, nil, err
	}
	rows, err := s.Read().QueryContext(ctx, "SELECT r.id,r.name,r.created_at,COALESCE(c.seq,0),r.paused_at IS NOT NULL,r.state='deleting',r.reason,r.root_approves,r.github_writes,r.git_signing,r.browser FROM rooms r LEFT JOIN conversation_reads c ON c.room=r.id AND c.conversation='feed' ORDER BY r.name")
	if err != nil {
		return contract.RoomListResponse{}, nil, err
	}
	defer rows.Close()
	rooms := []contract.RoomSummary{}
	for rows.Next() {
		var room contract.RoomSummary
		var created int64
		var approves, writes string
		if err := rows.Scan(&room.ID, &room.Name, &created, &room.LastRead, &room.Paused, &room.Deleting, &room.DeleteReason, &approves, &writes, &room.GitSigning, &room.Browser); err != nil {
			return contract.RoomListResponse{}, nil, err
		}
		if err := json.Unmarshal([]byte(approves), &room.RootApproves); err != nil {
			return contract.RoomListResponse{}, nil, err
		}
		var granted contract.GitHubWrites
		if err := json.Unmarshal([]byte(writes), &granted); err != nil {
			// A stored value that does not decode is that room's alone: it is off here, and its tools get no writes.
			if _, logged := s.unreadable.LoadOrStore(room.ID, true); !logged {
				log.Printf("room %s: stored githubWrites does not decode, so room.list shows it off: %v", room.ID, err)
			}
			granted = contract.GitHubWrites{}
		}
		if granted.On() {
			room.GitHubWrites = &granted
		}
		room.Created = time.UnixMilli(created).UTC()
		room.Waiting = []contract.OpID{}
		room.Working = []contract.SessionID{}
		rooms = append(rooms, room)
	}
	if err := rows.Err(); err != nil {
		return contract.RoomListResponse{}, nil, err
	}
	rows.Close()
	failed, err := s.Read().QueryContext(ctx, `SELECT s.room,COUNT(*) FILTER (WHERE `+failureKey+`!=''),COUNT(*) FILTER (WHERE b.state='pending' AND b.reason='room-host') FROM sessions s JOIN boxes b ON b.session=s.id WHERE s.closed_at IS NULL GROUP BY s.room`)
	if err != nil {
		return contract.RoomListResponse{}, nil, err
	}
	for failed.Next() {
		var id contract.RoomID
		var count, hostless int
		if err := failed.Scan(&id, &count, &hostless); err != nil {
			failed.Close()
			return contract.RoomListResponse{}, nil, err
		}
		for i := range rooms {
			if rooms[i].ID == id {
				rooms[i].Failed = count
				rooms[i].Hostless = hostless
			}
		}
	}
	err = failed.Err()
	failed.Close()
	if err != nil {
		return contract.RoomListResponse{}, nil, err
	}
	var itemsOut []RoomListItem
	for kind, query := range []string{
		"SELECT room,id,'','' FROM operations WHERE state='pending' AND class='owner' ORDER BY created_at",
		"SELECT s.room,s.id,s.name,t.id FROM sessions s JOIN turns t ON t.id=(SELECT id FROM turns WHERE session=s.id AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1) WHERE s.closed_at IS NULL ORDER BY s.created_at,s.id",
		"SELECT room,id,'','' FROM questions WHERE state='pending' ORDER BY asked_at",
	} {
		items, err := s.Read().QueryContext(ctx, query)
		if err != nil {
			return contract.RoomListResponse{}, nil, err
		}
		for items.Next() {
			var room, id, name, turn string
			if err := items.Scan(&room, &id, &name, &turn); err != nil {
				items.Close()
				return contract.RoomListResponse{}, nil, err
			}
			item := RoomListItem{Room: contract.RoomID(room), Name: name, Turn: contract.TurnID(turn)}
			switch kind {
			case 0:
				item.Operation = contract.OpID(id)
			case 1:
				item.Session = contract.SessionID(id)
			default:
				item.Question = contract.QuestionID(id)
			}
			itemsOut = append(itemsOut, item)
		}
		err = items.Err()
		items.Close()
		if err != nil {
			return contract.RoomListResponse{}, nil, err
		}
	}
	return contract.RoomListResponse{Rooms: rooms, Seq: seq}, itemsOut, nil
}

// SessionList reads a room's open sessions in creation order. A limit above zero cuts the list there, and Next names the session to
// continue after.
func (s *Store) SessionList(ctx context.Context, req contract.SessionListRequest, limit int) (contract.SessionListResponse, error) {
	// The seq is read first, so events after it may repeat what the list shows but never miss a change.
	var seq int64
	if err := s.Read().QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM events WHERE room=?", req.Room).Scan(&seq); err != nil {
		return contract.SessionListResponse{}, err
	}
	fetch := -1 // SQLite reads a negative LIMIT as no limit; a limit fetches one extra row to learn whether more follow
	if limit > 0 {
		fetch = limit + 1
	}
	rows, err := s.Read().QueryContext(ctx, `SELECT s.id,s.name,s.old_name,s.soul,COALESCE(s.parent,''),s.profile,COALESCE(b.id,''),COALESCE(b.state,''),COALESCE(b.reason,''),CASE WHEN b.state='deleted' THEN '' ELSE COALESCE(b.host,'') END,s.goal,COALESCE((SELECT steps FROM todos WHERE session=s.id),'[]'),
		COALESCE((SELECT id FROM turns WHERE session=s.id AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1),''),
		COALESCE((SELECT outcome FROM turns WHERE session=s.id AND ended_at IS NOT NULL AND outcome!='stopped' ORDER BY ended_at DESC LIMIT 1),''),
		s.shell_jobs, COALESCE(c.seq,0), s.created_at,
		(SELECT ended_at FROM turns WHERE session=s.id AND ended_at IS NOT NULL ORDER BY ended_at DESC LIMIT 1),
		EXISTS (SELECT 1 FROM shell_jobs j WHERE j.session=s.id), COALESCE(b.updated_at,0),
		s.repo, COALESCE((SELECT branch FROM session_branches WHERE session=s.id AND repo=s.repo ORDER BY created_at DESC,rowid DESC LIMIT 1),'')
		FROM sessions s LEFT JOIN boxes b ON b.session=s.id LEFT JOIN conversation_reads c ON c.room=s.room AND c.conversation='dm:'||s.id WHERE s.room=?1 AND s.closed_at IS NULL AND (?2='' OR s.parent=?2)
		AND (?3='' OR (s.created_at,s.id)>(SELECT created_at,id FROM sessions WHERE id=?3)) ORDER BY s.created_at,s.id LIMIT ?4`, req.Room, req.Parent, req.After, fetch)
	if err != nil {
		return contract.SessionListResponse{}, err
	}
	defer rows.Close()
	sessions := []contract.SessionSummary{}
	for rows.Next() {
		var session contract.SessionSummary
		var started, boxUpdated int64
		var lastTurn sql.NullInt64
		var steps string
		if err := rows.Scan(&session.ID, &session.Name, &session.OldName, &session.Soul, &session.Parent, &session.Profile, &session.Box, &session.BoxState, &session.BoxReason, &session.Host, &session.Goal, &steps, &session.Turn, &session.LastOutcome, &session.ShellJobs, &session.LastRead, &started, &lastTurn, &session.HadJobs, &boxUpdated, &session.Repo, &session.Branch); err != nil {
			return contract.SessionListResponse{}, err
		}
		if err := json.Unmarshal([]byte(steps), &session.Steps); err != nil {
			return contract.SessionListResponse{}, err
		}
		// The open turn survives for session.restart to resume, but nothing is running it.
		if session.BoxState == contract.BoxFailed || session.BoxState == contract.BoxLost {
			session.Turn = ""
		}
		if session.BoxState == contract.BoxStarting && session.BoxReason == box.SessionStartupReason {
			session.Start = &contract.BoxStartStatus{Host: session.Host, Step: contract.StartSession, StartedAt: time.UnixMilli(boxUpdated).UTC()}
		}
		session.StartedAt = time.UnixMilli(started).UTC()
		if lastTurn.Valid {
			session.LastTurnAt = time.UnixMilli(lastTurn.Int64).UTC()
		}

		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return contract.SessionListResponse{}, err
	}
	rows.Close()
	waits, err := sessionWaits(ctx, s.Read(), req.Room)
	if err != nil {
		return contract.SessionListResponse{}, err
	}
	for i := range sessions {
		sessions[i].Waiting = waits[sessions[i].ID]
	}
	var next contract.SessionID
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
		next = sessions[limit-1].ID
	}
	return contract.SessionListResponse{Sessions: sessions, Next: next, Seq: seq}, nil
}
