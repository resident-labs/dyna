package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// SetTodo replaces a session's list with the one in event's body. A step that stays as it was keeps the time it reached
// its state, and the same list again changes nothing, so it can't stand for progress.
func (s *Store) SetTodo(ctx context.Context, event contract.Event) error {
	body := event.Body.(contract.TodoChanged)
	return s.Write(ctx, func(tx *sql.Tx) error {
		old, err := readTodo(ctx, tx, body.Session)
		if err != nil {
			return err
		}
		same := len(old) == len(body.Steps)
		for i := range body.Steps {
			step := &body.Steps[i]
			step.Since = event.Time.UTC()
			for _, was := range old {
				if was.Text == step.Text && was.State == step.State && was.For == step.For {
					step.Since = was.Since
					break
				}
			}
			same = same && old[i] == *step
		}
		if same {
			return nil
		}
		if body.Steps == nil {
			body.Steps = []contract.TodoStep{}
		}
		steps, err := json.Marshal(body.Steps)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO todos(session,steps,changed_at) VALUES(?1,?2,?3)
			ON CONFLICT(session) DO UPDATE SET steps=?2,changed_at=?3,nudged=0,told=0`, body.Session, string(steps), event.Time.UnixMilli()); err != nil {
			return err
		}
		event.Body = body
		_, err = s.AppendEvent(tx, event)
		return err
	})
}

// Todo is a session's list as it is now.
func (s *Store) Todo(ctx context.Context, session contract.SessionID) ([]contract.TodoStep, error) {
	return readTodo(ctx, s.Read(), session)
}

func readTodo(ctx context.Context, q rowQuerier, session contract.SessionID) ([]contract.TodoStep, error) {
	var data string
	err := q.QueryRowContext(ctx, "SELECT steps FROM todos WHERE session=?", session).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var steps []contract.TodoStep
	return steps, json.Unmarshal([]byte(data), &steps)
}
