package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// TranscriptTurnRange is a turn's range in one file. End is nil for the last turn in that file.
type TranscriptTurnRange struct {
	Turn  contract.TurnID
	Path  string
	Start int64
	End   *int64
}

// TranscriptTurnRanges returns each file range for a turn, with the next start as its exclusive end.
func (s *Store) TranscriptTurnRanges(ctx context.Context, session contract.SessionID, turn contract.TurnID) ([]TranscriptTurnRange, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (r TranscriptTurnRange, err error) {
		err = rows.Scan(&r.Turn, &r.Path, &r.Start, &r.End)
		return
	}, `SELECT t.turn,t.path,t.start,(SELECT min(n.start) FROM transcript_turns n WHERE n.session=t.session AND n.path=t.path AND n.start>t.start) FROM transcript_turns t WHERE t.session=? AND t.turn=? ORDER BY t.path,t.start`, session, turn)
}

// TranscriptTurnsIntersecting returns turns intersecting the half-open append range [start,end).
func (s *Store) TranscriptTurnsIntersecting(ctx context.Context, session contract.SessionID, path string, start, end int64) ([]contract.TurnID, error) {
	if start >= end {
		return nil, nil
	}
	return queryAll(ctx, s.Read(), func(rows scanner) (turn contract.TurnID, err error) {
		err = rows.Scan(&turn)
		return
	}, `SELECT turn FROM transcript_turns WHERE session=? AND path=? AND start<? AND (start>=? OR start=(SELECT max(start) FROM transcript_turns WHERE session=? AND path=? AND start<=?)) ORDER BY start`, session, path, end, start, session, path, start)
}

// TranscriptTurnCleared returns the cleared_at timestamp for each turn in ids that started after a clear.
func (s *Store) TranscriptTurnCleared(ctx context.Context, session contract.SessionID, turns []contract.TurnID) (map[contract.TurnID]time.Time, error) {
	result := make(map[contract.TurnID]time.Time)
	if len(turns) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(turns)+1)
	args = append(args, session)
	for _, id := range turns {
		args = append(args, id)
	}
	placeholders := strings.Repeat("?,", len(turns)-1) + "?"
	rows, err := s.Read().QueryContext(ctx, `SELECT id,cleared_at FROM turns WHERE session=? AND cleared_at>0 AND id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id contract.TurnID
		var cleared int64
		if err := rows.Scan(&id, &cleared); err != nil {
			return nil, err
		}
		result[id] = time.UnixMilli(cleared).UTC()
	}
	return result, rows.Err()
}

// TranscriptTurnMetadata returns a bounded newest-first page without loading sent posts.
func (s *Store) TranscriptTurnMetadata(ctx context.Context, session contract.SessionID, before, exactTurn contract.TurnID, limit int, sinceClear bool) ([]contract.SessionWorkTurn, error) {
	// Select the boundary and page in one snapshot, before looking up any inputs
	// or file ranges. The clear event precedes every visible turn, including
	// while the next turn is still pending.
	query := `SELECT started_seq FROM turns WHERE session=?1 AND started_seq IS NOT NULL`
	args := []any{session}
	if sinceClear {
		query += ` AND started_seq > (SELECT COALESCE(MAX(seq),0) FROM events
			WHERE type='session.cleared' AND json_extract(CAST(body AS TEXT),'$.session')=?1)`
	}
	if before != "" {
		var cursor int64
		err := s.Read().QueryRowContext(ctx, `SELECT started_seq FROM turns WHERE id=? AND session=? AND started_seq IS NOT NULL`, before, session).Scan(&cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidWorkCursor
		}
		if err != nil {
			return nil, err
		}
		query += ` AND started_seq < ?`
		args = append(args, cursor)
	}
	if exactTurn != "" {
		query += ` AND id=?`
		args = append(args, exactTurn)
	}
	rows, err := s.Read().QueryContext(ctx, query+` ORDER BY started_seq DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	var seqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			return nil, err
		}
		seqs = append(seqs, seq)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	result := make([]contract.SessionWorkTurn, 0, len(seqs))
	for _, seq := range seqs {
		started, err := s.Event(ctx, seq)
		if err != nil {
			return nil, err
		}
		body := started.Body.(contract.TurnStarted)
		row := contract.SessionWorkTurn{Started: started, Inputs: []contract.Event{}, Posts: []contract.Event{}}
		for _, id := range body.Inputs {
			input, err := s.EventInRoom(ctx, started.Room, id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			row.Inputs = append(row.Inputs, input)
		}
		var endSeq sql.NullInt64
		err = s.Read().QueryRowContext(ctx, `SELECT min(seq) FROM events WHERE room=? AND type='turn.ended' AND from_kind='session' AND from_id=? AND json_extract(CAST(body AS TEXT),'$.turn')=? AND seq>?`, started.Room, session, body.Turn, seq).Scan(&endSeq)
		if err != nil {
			return nil, err
		}
		if endSeq.Valid {
			end, err := s.Event(ctx, endSeq.Int64)
			if err != nil {
				return nil, err
			}
			row.Ended = &end
		}
		result = append(result, row)
	}
	return result, nil
}

// Posts can be sent into other rooms. Bound the scan by the first matching
// end in the session's own room or the next turn, whichever comes first.
// Workflow deliveries to the session itself are inputs or steers, not sent posts.
const transcriptPostsQuery = ` FROM (
 SELECT t.id,t.session,t.started_seq,coalesce(
  (SELECT min(n.started_seq) FROM turns n WHERE n.session=t.session AND n.started_seq>t.started_seq),
  (SELECT max(seq)+1 FROM events)) AS next_seq
 FROM turns t WHERE t.session=? AND t.id=?
) t JOIN events e ON e.seq>t.started_seq AND e.seq<coalesce((
 SELECT min(ended.seq) FROM events ended
 WHERE ended.room=(SELECT room FROM sessions WHERE id=t.session) AND ended.type='turn.ended'
 AND ended.from_kind='session' AND ended.from_id=t.session AND ended.seq>t.started_seq AND ended.seq<t.next_seq
 AND json_extract(CAST(ended.body AS TEXT),'$.turn')=t.id), t.next_seq)
WHERE e.type IN ('post.created','service.sent') AND e.from_kind='session' AND e.from_id=t.session
AND coalesce(json_extract(CAST(e.body AS TEXT),'$.via.run'),'')=''`

// TranscriptTurnPost finds a session post made during a turn, including posts in other rooms.
func (s *Store) TranscriptTurnPost(ctx context.Context, session contract.SessionID, turn contract.TurnID, id contract.EventID) (contract.Event, bool, error) {
	var seq int64
	err := s.Read().QueryRowContext(ctx, `SELECT e.seq`+transcriptPostsQuery+` AND e.id=?`, session, turn, id).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return contract.Event{}, false, nil
	}
	if err != nil {
		return contract.Event{}, false, err
	}
	event, err := s.Event(ctx, seq)
	return event, err == nil, err
}

// TranscriptCallPosts returns up to limit posts and the total for each requested call.
func (s *Store) TranscriptCallPosts(ctx context.Context, session contract.SessionID, turn contract.TurnID, callIDs []string, limit int, visit func(string, contract.Event, int)) error {
	if len(callIDs) == 0 {
		return nil
	}
	// Rank only sequence numbers, then fetch bodies for the bounded page.
	// Join back to the requested positions after counting: duplicate IDs repeat
	// their visits in caller order without inflating the total.
	args := make([]any, 0, 2*len(callIDs)+3)
	for i, id := range callIDs {
		args = append(args, i, id)
	}
	args = append(args, session, turn, limit)
	query := `WITH calls(pos,id) AS MATERIALIZED (VALUES ` + strings.Repeat("(?,?),", len(callIDs)-1) + `(?,?)),
 posts AS (SELECT e.seq,e.at,json_extract(CAST(e.body AS TEXT),'$.toolCallId') AS call_id` + transcriptPostsQuery + `
 AND call_id IN (SELECT id FROM calls)),
 ranked AS (SELECT seq,call_id,count(*) OVER (PARTITION BY call_id) AS total,
 row_number() OVER (PARTITION BY call_id ORDER BY at,seq) AS n FROM posts)
 SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body,c.pos,r.total
 FROM ranked r JOIN calls c ON c.id=r.call_id JOIN events e ON e.seq=r.seq
 WHERE r.n<=? ORDER BY c.pos,r.n`
	rows, err := s.Read().QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pos, total int
		event, err := scanEvent(rows, &pos, &total)
		if err != nil {
			return err
		}
		visit(callIDs[pos], event, total)
	}
	return rows.Err()
}

// TranscriptSentPosts returns a bounded page ordered by event time and sequence.
func (s *Store) TranscriptSentPosts(ctx context.Context, session contract.SessionID, turn contract.TurnID, limit, offset int) ([]contract.Event, error) {
	query := `SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body` + transcriptPostsQuery
	rows, err := s.Read().QueryContext(ctx, query+` ORDER BY e.at,e.seq LIMIT ? OFFSET ?`, session, turn, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	posts := []contract.Event{}
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		posts = append(posts, event)
	}
	return posts, rows.Err()
}

// SaidPrefix starts the client ID of a post the engine made from a message in the transcript. The message's turn and ID follow.
const SaidPrefix = "said:"

// OpenTurn is the turn a session runs now, or "".
func (s *Store) OpenTurn(ctx context.Context, session contract.SessionID) (turn contract.TurnID, err error) {
	err = s.Read().QueryRowContext(ctx, "SELECT COALESCE((SELECT id FROM turns WHERE session=? AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1),'')", session).Scan(&turn)
	return turn, err
}

// TranscriptSaidPosts returns the posts made from a turn's messages, by message ID.
func (s *Store) TranscriptSaidPosts(ctx context.Context, room contract.RoomID, session contract.SessionID, turn contract.TurnID) (map[string]contract.Event, error) {
	prefix := SaidPrefix + string(turn) + ":"
	posts, err := queryAll(ctx, s.Read(), func(row scanner) (contract.Event, error) { return scanEvent(row) }, `SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body FROM events e WHERE e.room=? AND e.from_kind='session' AND e.from_id=? AND e.client_id>=? AND e.client_id<?`, room, session, prefix, SaidPrefix+string(turn)+";")
	said := make(map[string]contract.Event, len(posts))
	for _, post := range posts {
		said[strings.TrimPrefix(post.Body.(contract.PostCreated).ClientID, prefix)] = post
	}
	return said, err
}

// TranscriptSentPostsNewest returns a bounded newest-first page, without the posts whose text is a message of the transcript.
func (s *Store) TranscriptSentPostsNewest(ctx context.Context, session contract.SessionID, turn contract.TurnID, limit, offset int) ([]contract.Event, error) {
	query := `SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body` + transcriptPostsQuery
	return queryAll(ctx, s.Read(), func(row scanner) (contract.Event, error) { return scanEvent(row) }, query+` AND coalesce(e.client_id,'') NOT LIKE '`+SaidPrefix+`%' AND (?=0 OR e.seq<=?) ORDER BY e.seq DESC LIMIT ?`, session, turn, offset, offset, limit)
}

type TranscriptFile struct {
	Path  string
	Acked int64
}

func (s *Store) TranscriptFiles(ctx context.Context, session contract.SessionID) ([]TranscriptFile, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (f TranscriptFile, err error) {
		err = rows.Scan(&f.Path, &f.Acked)
		return
	}, `SELECT path,acked FROM transcript_offsets WHERE session=? ORDER BY path`, session)
}

func (s *Store) TranscriptDeliveries(ctx context.Context, session contract.SessionID) (map[contract.DeliverySeq]contract.TurnID, error) {
	rows, err := s.Read().QueryContext(ctx, "SELECT seq,turn FROM deliveries WHERE to_kind=? AND to_id=? AND turn IS NOT NULL", contract.PrincipalSession, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[contract.DeliverySeq]contract.TurnID)
	for rows.Next() {
		var seq contract.DeliverySeq
		var turn contract.TurnID
		if err := rows.Scan(&seq, &turn); err != nil {
			return nil, err
		}
		result[seq] = turn
	}
	return result, rows.Err()
}

// TranscriptSteers returns the deliveries a running turn took as messages to read, a child's reply among them. A machine wake, such as a shell job's end, does not split the turn's work.
func (s *Store) TranscriptSteers(ctx context.Context, session contract.SessionID) (map[contract.DeliverySeq]bool, error) {
	rows, err := s.Read().QueryContext(ctx, "SELECT d.seq FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind=? AND d.to_id=? AND d.queue IS NOT NULL AND e.type IN ('post.created','question.answered','turn.ended','service.message')", contract.PrincipalSession, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[contract.DeliverySeq]bool)
	for rows.Next() {
		var seq contract.DeliverySeq
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		result[seq] = true
	}
	return result, rows.Err()
}

// TranscriptRoom finds a session's room, including a closed session in transcript history.
func (s *Store) TranscriptRoom(ctx context.Context, session contract.SessionID) (contract.RoomID, error) {
	var room contract.RoomID
	err := s.Read().QueryRowContext(ctx, "SELECT room FROM sessions WHERE id=?", session).Scan(&room)
	return room, err
}

// ShownMessages keeps end-of-turn replay from routing a message a second
// time after a name changed. A room mention can have posted in another room.
func (s *Store) ShownMessages(ctx context.Context, session contract.SessionID, turn contract.TurnID) (map[string]bool, error) {
	prefix := SaidPrefix + string(turn) + ":"
	rows, err := s.Read().QueryContext(ctx, `SELECT message FROM transcript_commentary WHERE turn=?
 UNION ALL SELECT substr(client_id,length(?)+1) FROM events WHERE room IN (SELECT id FROM rooms)
 AND from_kind='session' AND from_id=? AND client_id>=? AND client_id<?`, turn, prefix, session, prefix, SaidPrefix+string(turn)+";")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shown := map[string]bool{}
	for rows.Next() {
		var message string
		if err := rows.Scan(&message); err != nil {
			return nil, err
		}
		shown[message] = true
	}
	return shown, rows.Err()
}

// RecordCommentary keeps text out of events, deliveries, notifications and agent
// context. Anchor it after the room's latest event without consuming a sequence
// number. Replaying the transcript at turn end must not move the first copy.
func (s *Store) RecordCommentary(ctx context.Context, session Session, turn contract.TurnID, message, text string, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO transcript_commentary(room,session,turn,message,seq,at,text)
 VALUES(?1,?2,?3,?4,(SELECT max(seq) FROM events WHERE room=?1),?5,?6)
 ON CONFLICT(turn,message) DO NOTHING`, session.Room, session.ID, turn, message, at.UnixMilli(), text)
		return err
	})
}

// Commentary pages by insertion ID, including multiple comments after the same event.
func (s *Store) Commentary(ctx context.Context, req contract.TranscriptCommentaryRequest) (contract.TranscriptCommentaryResponse, error) {
	var out contract.TranscriptCommentaryResponse
	const limit = 100
	rows, err := s.Read().QueryContext(ctx, `SELECT id,session,turn,message,seq,at,text FROM transcript_commentary
 WHERE room=?1 AND seq>=?2 AND (?3=0 OR seq<=?3) AND id>?4 ORDER BY seq,id LIMIT ?5`, req.Room, req.FromSeq, req.ThroughSeq, req.After, limit+1)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var last int64
	size := 0
	for rows.Next() {
		var item contract.CommentaryItem
		var id, at int64
		var message string
		if err := rows.Scan(&id, &item.Session, &item.Turn, &message, &item.Seq, &at, &item.Text); err != nil {
			return out, err
		}
		size += len(item.Text)
		if len(out.Items) == limit || last != 0 && size > 256<<10 {
			out.Next = last
			break
		}
		item.ID = SaidPrefix + string(item.Turn) + ":" + message
		item.At = time.UnixMilli(at).UTC()
		out.Items = append(out.Items, item)
		last = id
	}
	return out, rows.Err()
}
