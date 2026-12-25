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

// A member runs its room: it is an open session with no parent. A room with one has a root, and a room with more has a council.

// cantReceiveSQL is cantReceive for a session m and its box mb.
var cantReceiveSQL = func() string {
	reasons := make([]string, len(lasting))
	for i, reason := range lasting {
		reasons[i] = "'" + string(reason) + "'"
	}
	return `(m.state='closing' OR COALESCE(mb.want,'') IN ('close','discard') OR COALESCE(mb.state,'') IN ('failed','lost') OR (COALESCE(mb.state,'')='pending' AND COALESCE(mb.reason,'') IN (` + strings.Join(reasons, ",") + `)))`
}()

// pickOrder ranks members for what goes to any one of them: one that can receive, then a free one, then the one something
// last woke longest ago.
var pickOrder = cantReceiveSQL + `,
	EXISTS (SELECT 1 FROM turns WHERE session=m.id AND ended_at IS NULL) OR EXISTS (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=m.id AND wake=1 AND state IN ('pending','taken')),
	COALESCE((SELECT seq FROM deliveries WHERE to_kind='session' AND to_id=m.id AND wake=1 ORDER BY seq DESC LIMIT 1),0),m.created_at,m.id`

const members = `sessions m LEFT JOIN boxes mb ON mb.session=m.id WHERE m.parent IS NULL AND m.closed_at IS NULL AND m.room=`

// pickMember is a subquery for the member that gets what a room's root would get. room is an SQL expression.
func pickMember(room string) string {
	return `(SELECT m.id FROM ` + members + room + ` ORDER BY ` + pickOrder + ` LIMIT 1)`
}

// inCouncil says in SQL that a session is one of several members.
func inCouncil(session string) string {
	return `EXISTS (SELECT 1 FROM sessions a JOIN sessions b ON b.room=a.room AND b.id!=a.id AND b.parent IS NULL AND b.closed_at IS NULL WHERE a.id=` + session + ` AND a.parent IS NULL AND a.closed_at IS NULL)`
}

// rankMembers puts a council's members first and in pick order. A room with one member needs no order.
func rankMembers(ctx context.Context, q sqlQuery, id contract.RoomID, nodes []room.Node) ([]room.Node, error) {
	count := 0
	byID := make(map[contract.SessionID]room.Node, len(nodes))
	for _, node := range nodes {
		byID[node.ID] = node
		if node.Parent == "" {
			count++
		}
	}
	if count < 2 {
		return nodes, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT m.id,`+cantReceiveSQL+` FROM `+members+`? ORDER BY `+pickOrder, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ranked := make([]room.Node, 0, len(nodes))
	for rows.Next() {
		var member contract.SessionID
		var down bool
		if err := rows.Scan(&member, &down); err != nil {
			return nil, err
		}
		node := byID[member]
		node.Down = down
		ranked = append(ranked, node)
	}
	for _, node := range nodes {
		if node.Parent != "" {
			ranked = append(ranked, node)
		}
	}
	return ranked, rows.Err()
}

// FollowUp is the member that got the owner's last request in the room's feed, or "" when none did or it can't receive now.
func (s *Store) FollowUp(ctx context.Context, id contract.RoomID) (contract.SessionID, error) {
	var member contract.SessionID
	var down bool
	err := s.Read().QueryRowContext(ctx, `SELECT m.id,`+cantReceiveSQL+` FROM events e JOIN deliveries d ON d.seq=e.seq AND d.to_kind='session' JOIN sessions m ON m.id=d.to_id LEFT JOIN boxes mb ON mb.session=m.id
		WHERE e.room=? AND e.type='post.created' AND e.from_kind='owner' AND e.home IS NULL AND m.parent IS NULL AND m.closed_at IS NULL ORDER BY e.seq DESC LIMIT 1`, id).Scan(&member, &down)
	if errors.Is(err, sql.ErrNoRows) || down {
		return "", nil
	}
	return member, err
}

// EventAuthor is the session that wrote an event of the room, or "" for anyone else.
func (s *Store) EventAuthor(ctx context.Context, room contract.RoomID, id contract.EventID) (contract.SessionID, error) {
	var author contract.SessionID
	err := s.Read().QueryRowContext(ctx, "SELECT from_id FROM events WHERE id=? AND room=? AND from_kind='session'", id, room).Scan(&author)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return author, err
}

// CouncilHistory is what the owner and the members said in the feed since member last heard from the owner there or wrote
// there itself, at most 20 messages and 4,000 characters, oldest first.
func (s *Store) CouncilHistory(ctx context.Context, id contract.RoomID, member contract.SessionID) (string, error) {
	rows, err := s.Read().QueryContext(ctx, `SELECT CASE e.from_kind WHEN 'owner' THEN 'the owner' ELSE f.name END,
		COALESCE(json_extract(CAST(e.body AS TEXT),'$.text'),json_extract(CAST(e.body AS TEXT),'$.final')),
		e.from_id=?2 OR EXISTS (SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=?2 AND seq=e.seq)
		FROM events e LEFT JOIN sessions f ON f.id=e.from_id
		WHERE e.room=?1 AND e.home IS NULL AND (e.from_kind='owner' OR f.parent IS NULL AND e.from_kind='session')
		AND (e.type='post.created' OR e.type='turn.ended' AND EXISTS (SELECT 1 FROM json_each(CAST(e.body AS TEXT),'$.replies') r WHERE json_extract(r.value,'$.reply.target.kind')='owner' AND json_extract(r.value,'$.reply.home.kind')='feed'))
		ORDER BY e.seq DESC LIMIT 20`, id, member)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for left := 4000; rows.Next(); {
		var from string
		var text sql.NullString
		var known bool
		if err := rows.Scan(&from, &text, &known); err != nil {
			return "", err
		}
		if known {
			break
		}
		line := []rune(from + ": " + text.String)
		if len(line) > left {
			line = append(line[:left], '…')
		}
		lines = append([]string{string(line)}, lines...)
		if left -= len(line); left <= 0 {
			break
		}
	}
	return strings.Join(lines, "\n"), rows.Err()
}

// Member is one session that runs a room, and where it looks first.
type Member struct {
	ID          contract.SessionID
	Name        string
	Profile     contract.ProfileName
	Perspective string
}

// Members lists the sessions that run a room, oldest first.
func (s *Store) Members(ctx context.Context, id contract.RoomID) ([]Member, error) {
	return listMembers(ctx, s.Read(), id)
}

func listMembers(ctx context.Context, q sqlQuery, id contract.RoomID) ([]Member, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,name,profile,perspective FROM sessions WHERE room=? AND parent IS NULL AND closed_at IS NULL ORDER BY created_at,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.ID, &m.Name, &m.Profile, &m.Perspective); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// councilEvent records a change of who runs the room and tells the session it is about, without a wake.
func (s *Store) councilEvent(ctx context.Context, tx *sql.Tx, event contract.Event) error {
	body := event.Body.(contract.CouncilChanged)
	seq, err := s.AppendEvent(tx, event)
	if err != nil {
		return err
	}
	return s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: body.Session}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}})
}

// nameRoot gives a member that is still called root a first name, since @root reaches any member of a council.
func (s *Store) nameRoot(ctx context.Context, tx *sql.Tx, event contract.Event) error {
	var root contract.SessionID
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE room=? AND name='root' AND parent IS NULL AND closed_at IS NULL", event.Room).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	name, err := freeName(ctx, tx, event.Room)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET name=?,old_name='root' WHERE id=?", name, root); err != nil {
		return err
	}
	_, err = s.appendEngineEvent(tx, event.Room, event.Time, contract.SessionRenamed{Session: root, Name: name, Previous: "root"})
	return err
}

// Promote makes a session of the crew a member. Members hold no goals, so a goal it held stays open with no holder.
func (s *Store) Promote(ctx context.Context, event contract.Event) error {
	body := event.Body.(contract.CouncilChanged)
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkCouncilCaller(ctx, tx, event); err != nil {
			return err
		}
		var parent, state string
		var task bool
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(parent,''),state,EXISTS (SELECT 1 FROM task_sessions WHERE session=sessions.id) FROM sessions WHERE id=? AND room=? AND closed_at IS NULL", body.Session, event.Room).Scan(&parent, &state, &task); err != nil {
			return err
		}
		switch {
		case parent == "":
			return &TreeError{Message: "that session is a member already"}
		case state != "open":
			return ErrSessionClosing
		case task:
			return &TreeError{Message: "a task's session can't be a member"}
		}
		if err := s.nameRoot(ctx, tx, event); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET parent=NULL,perspective=? WHERE id=?", body.Perspective, body.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE goals SET session=NULL,updated_at=? WHERE session=? AND state='active'", event.Time.UnixMilli(), body.Session); err != nil {
			return err
		}
		return s.councilEvent(ctx, tx, event)
	})
}

// SetPerspective changes where a member looks first.
func (s *Store) SetPerspective(ctx context.Context, event contract.Event) error {
	body := event.Body.(contract.CouncilChanged)
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkCouncilCaller(ctx, tx, event); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "UPDATE sessions SET perspective=? WHERE id=? AND room=? AND parent IS NULL AND closed_at IS NULL", body.Perspective, body.Session, event.Room)
		if err := noRows(result, err, ErrNotMember); err != nil {
			return err
		}
		return s.councilEvent(ctx, tx, event)
	})
}

var ErrNotMember = &TreeError{Message: "that session is not a member of the council"}

func checkCouncilCaller(ctx context.Context, tx *sql.Tx, event contract.Event) error {
	tree, err := loadTree(ctx, tx, event.Room)
	if err != nil {
		return err
	}
	if event.From.Kind != contract.PrincipalOwner && !tree.IsMember(event.From.Session) {
		return ErrTreeForbidden
	}
	return nil
}

// Demote moves a member into the crew under another one, which takes over its jobs and host grants. It returns that member.
func (s *Store) Demote(ctx context.Context, event contract.Event) (contract.SessionID, error) {
	body := event.Body.(contract.CouncilChanged)
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkCouncilCaller(ctx, tx, event); err != nil {
			return err
		}
		tree, err := loadTree(ctx, tx, event.Room)
		if err != nil {
			return err
		}
		if !tree.IsMember(body.Session) {
			return ErrNotMember
		}
		if body.Parent = tree.OtherMember(body.Session); body.Parent == "" {
			return &TreeError{Message: "a room needs a member, and this is its last one"}
		}
		jobs, err := listIDs[contract.SessionID](ctx, tx, "SELECT id FROM sessions WHERE parent=? AND closed_at IS NULL", body.Session)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET parent=? WHERE id=?", body.Parent, job); err != nil {
				return err
			}
			if _, err := s.appendEngineEvent(tx, event.Room, event.Time, contract.SessionMoved{Session: job, NewParent: body.Parent}); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET parent=?,perspective='' WHERE id=?", body.Parent, body.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE grants SET to_id=? WHERE to_kind='session' AND to_id=? AND kind='hostexec' AND revoked_at IS NULL AND expired_at IS NULL", body.Parent, body.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE subscriptions SET wake_id=? WHERE wake_kind='session' AND wake_id=? AND scope=?", body.Parent, body.Session, contract.ScopeRoom); err != nil {
			return err
		}
		event.Body = body
		return s.councilEvent(ctx, tx, event)
	})
	return body.Parent, err
}

// VoteOpen is how long a vote waits for answers.
const VoteOpen = 10 * time.Minute

var ErrVoteAnswered = errors.New("you answered this vote")

// AskCouncil opens a vote and sends the question to every member but the one asking, whose answer is yes.
func (s *Store) AskCouncil(ctx context.Context, event contract.Event) error {
	body := event.Body.(contract.VoteAsked)
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkCouncilCaller(ctx, tx, event); err != nil {
			return err
		}
		all, err := listMembers(ctx, tx, event.Room)
		if err != nil {
			return err
		}
		if len(all) < 2 {
			return &TreeError{Message: "this room has one member, so there is nobody to ask"}
		}
		at := event.Time.UnixMilli()
		if _, err := tx.ExecContext(ctx, "INSERT INTO votes(id,room,by_kind,by_id,question,closes_at) VALUES(?,?,?,?,?,?)", body.Vote, event.Room, event.From.Kind, event.From.Session, body.Question, body.Closes.UnixMilli()); err != nil {
			return err
		}
		for _, m := range all {
			var answer contract.VoteAnswer
			var answered int64
			if m.ID == event.From.Session {
				answer, answered = contract.VoteYes, at
			} else {
				body.Members = append(body.Members, contract.VoteMember{Session: m.ID, Perspective: m.Perspective})
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO vote_answers(vote,session,answer,at) VALUES(?,?,?,?)", body.Vote, m.ID, answer, answered); err != nil {
				return err
			}
		}
		event.Body = body
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		for _, m := range body.Members {
			if err := s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: m.Session}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true}); err != nil {
				return err
			}
		}
		return nil
	})
}

// AnswerVote stores one member's answer. Nobody sees it until the vote closes, which the last answer does. An answer after
// that goes to whoever asked on its own.
func (s *Store) AnswerVote(ctx context.Context, room contract.RoomID, member contract.SessionID, req contract.CouncilAnswerRequest, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var given contract.VoteAnswer
		var closed bool
		if err := tx.QueryRowContext(ctx, "SELECT a.answer,v.closed_at!=0 FROM votes v JOIN vote_answers a ON a.vote=v.id WHERE v.id=? AND v.room=? AND a.session=?", req.Vote, room, member).Scan(&given, &closed); err != nil {
			return err
		}
		if given != "" {
			return ErrVoteAnswered
		}
		if _, err := tx.ExecContext(ctx, "UPDATE vote_answers SET answer=?,reason=?,at=? WHERE vote=? AND session=?", req.Answer, req.Reason, at.UnixMilli(), req.Vote, member); err != nil {
			return err
		}
		if closed {
			return s.tellVote(ctx, tx, req.Vote, member, at)
		}
		var missing bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM vote_answers WHERE vote=? AND answer='')", req.Vote).Scan(&missing); err != nil || missing {
			return err
		}
		return s.tellVote(ctx, tx, req.Vote, "", at)
	})
}

// CloseVotes closes the votes whose time is up.
func (s *Store) CloseVotes(ctx context.Context, now time.Time) error {
	due, err := listIDs[contract.VoteID](ctx, s.Read(), "SELECT id FROM votes WHERE closed_at=0 AND closes_at<=?", now.UnixMilli())
	if err != nil || len(due) == 0 {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		for _, vote := range due {
			if err := s.tellVote(ctx, tx, vote, "", now); err != nil {
				return err
			}
		}
		return nil
	})
}

// tellVote closes a vote and gives whoever asked every answer, or with late only that member's answer to a closed one.
func (s *Store) tellVote(ctx context.Context, tx *sql.Tx, vote contract.VoteID, late contract.SessionID, at time.Time) error {
	if late == "" {
		result, err := tx.ExecContext(ctx, "UPDATE votes SET closed_at=? WHERE id=? AND closed_at=0", at.UnixMilli(), vote)
		if err := noRows(result, err, sql.ErrNoRows); errors.Is(err, sql.ErrNoRows) {
			return nil // It closed in between.
		} else if err != nil {
			return err
		}
	}
	body := contract.VoteClosed{Vote: vote, Late: late != ""}
	var room contract.RoomID
	if err := tx.QueryRowContext(ctx, "SELECT room,by_kind,by_id,question FROM votes WHERE id=?", vote).Scan(&room, &body.By.Kind, &body.By.Session, &body.Question); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT a.session,s.name,a.answer,a.reason FROM vote_answers a JOIN sessions s ON s.id=a.session WHERE a.vote=?1 AND (?2='' OR a.session=?2) ORDER BY s.created_at,s.id", vote, late)
	if err != nil {
		return err
	}
	defer rows.Close()
	answers, yes, others := 0, 0, 0
	for rows.Next() {
		var a contract.VoteReply
		if err := rows.Scan(&a.Session, &a.Name, &a.Answer, &a.Reason); err != nil {
			return err
		}
		body.Answers = append(body.Answers, a)
		if a.Answer == "" {
			continue
		}
		answers++
		if a.Answer != contract.VoteNo {
			yes++
			if a.Session != body.By.Session {
				others++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	// More than half of the answers, with one from somebody who didn't ask. A missing answer is not a no.
	body.Passed = !body.Late && 2*yes > answers && others > 0
	seq, err := s.appendEngineEvent(tx, room, at, body)
	if err != nil || body.By.Kind != contract.PrincipalSession {
		return err
	}
	// Another member gets it when the one that asked left or can't receive.
	var to contract.SessionID
	if err := tx.QueryRowContext(ctx, `SELECT m.id FROM `+members+`? ORDER BY m.id=? AND NOT `+cantReceiveSQL+` DESC,`+pickOrder+` LIMIT 1`, room, body.By.Session).Scan(&to); errors.Is(err, sql.ErrNoRows) {
		return nil // The room is being deleted, and nobody is left to tell.
	} else if err != nil {
		return err
	}
	return s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: to}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
}

// workingHelpers names the sessions in order, other than target, that run a turn now.
func (s *Store) workingHelpers(ctx context.Context, target contract.SessionID, order []contract.SessionID) (string, error) {
	var names []string
	for _, id := range order {
		var name string
		err := s.Read().QueryRowContext(ctx, "SELECT name FROM sessions s WHERE id=? AND id!=? AND EXISTS (SELECT 1 FROM turns WHERE session=s.id AND ended_at IS NULL)", id, target).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return strings.Join(names, ", "), nil
}

// RefuseWorkingHelpers refuses a close that would also stop helpers in the middle of their work.
func (s *Store) RefuseWorkingHelpers(ctx context.Context, target contract.SessionID, order []contract.SessionID) error {
	names, err := s.workingHelpers(ctx, target, order)
	if err != nil || names == "" {
		return err
	}
	return &TreeError{Message: fmt.Sprintf("closing it would also close its helpers, and %s still working; wait for them, or close with --with-helpers", names)}
}
