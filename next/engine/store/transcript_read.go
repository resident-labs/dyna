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

// A workflow posts to its own session as that session. It belongs among inputs or steers, not also among sent posts.
const transcriptPostsQuery = ` FROM events e JOIN turns t ON t.session=? AND t.id=?
WHERE e.type IN ('post.created','service.sent') AND e.from_kind='session' AND e.from_id=t.session
AND e.seq>t.started_seq
AND coalesce(json_extract(CAST(e.body AS TEXT),'$.via.run'),'')=''
AND NOT EXISTS (SELECT 1 FROM turns n WHERE n.session=t.session AND n.started_seq>t.started_seq AND n.started_seq<=e.seq)
AND NOT EXISTS (SELECT 1 FROM events ended WHERE ended.room=(SELECT room FROM sessions WHERE id=t.session) AND ended.type='turn.ended' AND ended.from_kind='session' AND ended.from_id=t.session AND json_extract(CAST(ended.body AS TEXT),'$.turn')=t.id AND ended.seq>t.started_seq AND ended.seq<=e.seq)`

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
	filter := transcriptPostsQuery + ` AND json_extract(CAST(e.body AS TEXT),'$.toolCallId')=?`
	for _, callID := range callIDs {
		var total int
		if err := s.Read().QueryRowContext(ctx, `SELECT count(*)`+filter, session, turn, callID).Scan(&total); err != nil {
			return err
		}
		if total == 0 {
			continue
		}
		rows, err := s.Read().QueryContext(ctx, `SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body`+filter+` ORDER BY e.at,e.seq LIMIT ?`, session, turn, callID, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			event, err := scanEvent(rows)
			if err != nil {
				rows.Close()
				return err
			}
			visit(callID, event, total)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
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

// TranscriptSentPostsNewest returns a bounded newest-first page.
func (s *Store) TranscriptSentPostsNewest(ctx context.Context, session contract.SessionID, turn contract.TurnID, limit, offset int) ([]contract.Event, error) {
	query := `SELECT e.seq,e.id,e.at,e.room,e.type,e.from_kind,e.from_id,e.body` + transcriptPostsQuery
	return queryAll(ctx, s.Read(), func(row scanner) (contract.Event, error) { return scanEvent(row) }, query+` AND (?=0 OR e.seq<=?) ORDER BY e.seq DESC LIMIT ?`, session, turn, offset, offset, limit)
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
