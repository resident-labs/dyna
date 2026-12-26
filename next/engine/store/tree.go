package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

// sqlQuery matches database/sql's variadic query API, which requires any for SQL arguments.
type sqlQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// RoomTree loads open sessions in a room for the pure tree rules.
func (s *Store) RoomTree(ctx context.Context, id contract.RoomID) (room.Tree, error) {
	return loadTree(ctx, s.Read(), id)
}

func (s *Store) ClosingLeaf(ctx context.Context, id contract.SessionID) (bool, error) {
	var leaf bool
	err := s.Read().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions s WHERE s.id=? AND s.state='closing' AND s.closed_at IS NULL AND NOT EXISTS (SELECT 1 FROM sessions c WHERE c.parent=s.id AND c.closed_at IS NULL))", id).Scan(&leaf)
	return leaf, err
}

// MarkClosing blocks child starts across the subtree in one write.
func (s *Store) MarkClosing(ctx context.Context, target contract.SessionID, discard bool, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE sub(id) AS (
			SELECT ? UNION SELECT s.id FROM sessions s JOIN sub ON s.parent=sub.id WHERE s.closed_at IS NULL
		) UPDATE sessions SET state='closing' WHERE id IN (SELECT id FROM sub) AND closed_at IS NULL`, target)
		if err != nil {
			return err
		}
		if err := s.finishTask(ctx, tx, target, contract.TaskBlocked, "The task lead was closed.", time.Now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE standing_tasks SET state='cancelled',due_at=0 WHERE lead=?`, target); err != nil {
			return err
		}
		if err := s.withdrawQuestions(ctx, tx, at); err != nil {
			return err
		}
		if err := s.withdrawGrantRequests(ctx, tx, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE hostexec_runs SET stopped='closed' WHERE ended_at IS NULL AND grant_id IN (SELECT g.id FROM grants g JOIN sessions s ON s.id=g.to_id WHERE g.to_kind='session' AND s.state='closing')`); err != nil {
			return err
		}
		want := WantClose
		if discard {
			want = WantDiscard
		}
		_, err = tx.ExecContext(ctx, `WITH RECURSIVE sub(id) AS (
			SELECT ? UNION SELECT s.id FROM sessions s JOIN sub ON s.parent=sub.id WHERE s.closed_at IS NULL
		) UPDATE boxes SET want=?,due_at=0 WHERE session IN (SELECT id FROM sub) AND want!='discard'`, target, want)
		return err
	})
}

// TreeError reports a tree rule refusal from the write transaction.
type TreeError struct{ Message string }

func (e *TreeError) Error() string { return e.Message }

func loadTree(ctx context.Context, q sqlQuery, id contract.RoomID) (room.Tree, error) {
	// Only members need ranking. Read them and the crew in one snapshot so
	// a concurrent promotion cannot make a session disappear or appear twice.
	rows, err := q.QueryContext(ctx, `WITH council AS (
 SELECT m.id, `+cantReceiveSQL+` AS down, row_number() OVER (ORDER BY `+pickOrder+`) AS priority
 FROM `+members+`?1)
 SELECT s.id,coalesce(s.parent,''),coalesce(b.host,''),coalesce(c.down,0)
 FROM sessions s LEFT JOIN boxes b ON b.session=s.id LEFT JOIN council c ON c.id=s.id
 WHERE s.room=?1 AND s.closed_at IS NULL ORDER BY c.priority`, id)
	if err != nil {
		return room.Tree{}, err
	}
	defer rows.Close()
	var nodes []room.Node
	for rows.Next() {
		var node room.Node
		if err := rows.Scan(&node.ID, &node.Parent, &node.Host, &node.Down); err != nil {
			return room.Tree{}, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return room.Tree{}, err
	}
	return room.NewTree(nodes), nil
}

func checkDepth(depth, limit int) error {
	if limit > 0 && depth > limit {
		return &TreeError{Message: fmt.Sprintf("session depth %d exceeds limit %d; a session this deep starts no child, so do the work yourself or ask your parent to start it", depth, limit)}
	}
	return nil
}
