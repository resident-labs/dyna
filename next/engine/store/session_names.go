package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// SessionNames returns the names of the requested sessions, including closed sessions.
func (s *Store) SessionNames(ctx context.Context, ids []contract.SessionID) (map[contract.SessionID]string, error) {
	names := map[contract.SessionID]string{}
	if len(ids) == 0 {
		return names, nil
	}
	// database/sql requires a heterogeneous argument slice.
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.Read().QueryContext(ctx, "SELECT id,name FROM sessions WHERE id IN (?"+strings.Repeat(",?", len(ids)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id contract.SessionID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

// SessionPromptFacts returns a session's room and parent names and its SOUL.md.
func (s *Store) SessionPromptFacts(ctx context.Context, session contract.SessionID) (room, parent, soul string, err error) {
	err = s.Read().QueryRowContext(ctx, "SELECT r.name,COALESCE(p.name,''),s.soul FROM sessions s JOIN rooms r ON r.id=s.room LEFT JOIN sessions p ON p.id=s.parent WHERE s.id=?", session).Scan(&room, &parent, &soul)
	return room, parent, soul, err
}

// checkNameFree refuses a name that an open session in the room has, or that is mentioned the same way.
func checkNameFree(ctx context.Context, tx *sql.Tx, room contract.RoomID, name string) error {
	var taken contract.SessionID
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE room=? AND replace(name,' ','-')=? COLLATE NOCASE AND closed_at IS NULL", room, contract.MentionName(name)).Scan(&taken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: session %s (%s) is already open in this room; send it the work, close it first, or pick another name", ErrNameTaken, name, taken)
}

// freeName picks a first name for a session. A name the room never used comes first, so an old post's name keeps meaning one
// agent for as long as possible, then the one that no open session has or had for the longest time. The name of an open room is
// never picked, since it would hide that room from this one.
func freeName(ctx context.Context, tx *sql.Tx, id contract.RoomID) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name,old_name,closed_at FROM sessions WHERE room=?", id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	open, freed := map[string]bool{}, map[string]int64{}
	for rows.Next() {
		var name, old string
		var closed sql.NullInt64
		if err := rows.Scan(&name, &old, &closed); err != nil {
			return "", err
		}
		for _, n := range []string{strings.ToLower(name), strings.ToLower(old)} {
			open[n] = open[n] || !closed.Valid
			freed[n] = max(freed[n], closed.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	taken, err := tx.QueryContext(ctx, "SELECT name FROM rooms WHERE state='open'")
	if err != nil {
		return "", err
	}
	defer taken.Close()
	for taken.Next() {
		var name string
		if err := taken.Scan(&name); err != nil {
			return "", err
		}
		open[strings.ToLower(name)] = true
	}
	if err := taken.Err(); err != nil {
		return "", err
	}
	names := slices.Clone(room.FirstNames)
	rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	free := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return open[strings.ToLower(n)] })
	if len(free) > 0 {
		return slices.MinFunc(free, func(a, b string) int {
			return cmp.Compare(freed[strings.ToLower(a)], freed[strings.ToLower(b)])
		}), nil
	}
	for n := 2; ; n++ {
		if name := fmt.Sprintf("%s-%d", names[0], n); !open[strings.ToLower(name)] {
			return name, nil
		}
	}
}

// RenameSession stores the name in event's body, picks one when it is empty, and tells the session without a wake. It returns the name the session has now.
func (s *Store) RenameSession(ctx context.Context, event contract.Event) (string, error) {
	body := event.Body.(contract.SessionRenamed)
	err := s.Write(ctx, func(tx *sql.Tx) error {
		tree, err := loadTree(ctx, tx, event.Room)
		if err != nil {
			return err
		}
		if !tree.CanManage(event.From, body.Session) {
			return ErrTreeForbidden
		}
		var current string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM sessions WHERE id=?", body.Session).Scan(&current); err != nil {
			return err
		}
		switch {
		case current == "root":
			return &TreeError{Message: "a room's root keeps its name"}
		case body.Name == "":
			if body.Name, err = freeName(ctx, tx, event.Room); err != nil {
				return err
			}
		case body.Name == current:
			return nil
		case !strings.EqualFold(contract.MentionName(body.Name), contract.MentionName(current)):
			if err := checkNameFree(ctx, tx, event.Room, body.Name); err != nil {
				return err
			}
		}
		body.Previous = current
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET name=?,old_name=? WHERE id=?", body.Name, current, body.Session); err != nil {
			return err
		}
		event.Body = body
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		return s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: body.Session}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}})
	})
	return body.Name, err
}

// SetSoul stores the SOUL.md in event's body. The session's next turn reads it as a changed prompt, so nothing wakes it.
func (s *Store) SetSoul(ctx context.Context, event contract.Event) error {
	body := event.Body.(contract.SessionSoulChanged)
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE sessions SET soul=? WHERE id=? AND closed_at IS NULL", body.Soul, body.Session)
		if err := noRows(result, err, ErrNotFound); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
}
