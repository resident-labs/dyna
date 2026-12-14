package store

import (
	"context"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// WorkerTranscript locates a v1 worker's saved conversation. A resumed run copied
// finished steps, but their files stayed with the crew that ran them.
type WorkerTranscript struct {
	Session                 contract.SessionID
	Turn                    contract.TurnID
	Key, Prompt, Transcript string
	Started, Ended          time.Time
}

func (s *Store) WorkflowWorker(ctx context.Context, session contract.SessionID, key string) (WorkerTranscript, error) {
	worker := WorkerTranscript{Session: session, Key: key}
	var started, ended int64
	err := s.Read().QueryRowContext(ctx, `SELECT detail,transcript,started_at,ended_at FROM workflow_steps
		WHERE key=? AND run=(SELECT id FROM workflow_runs WHERE session=?)`, key, session).Scan(&worker.Prompt, &worker.Transcript, &started, &ended)
	if err != nil || worker.Transcript == "" {
		return worker, err
	}
	worker.Started, worker.Ended = time.UnixMilli(started).UTC(), fromMillis(ended)
	err = s.Read().QueryRowContext(ctx, `SELECT r.session FROM workflow_runs r JOIN workflow_steps t ON t.run=r.id AND t.key=?
		WHERE r.room=(SELECT room FROM workflow_runs WHERE session=?) AND t.transcript=? ORDER BY r.started_at LIMIT 1`, key, session, worker.Transcript).Scan(&worker.Session)
	if err != nil {
		return worker, err
	}
	err = s.Read().QueryRowContext(ctx, "SELECT turn FROM transcript_turns WHERE session=? AND path=? ORDER BY start DESC LIMIT 1", worker.Session, worker.Transcript).Scan(&worker.Turn)
	if errors.Is(err, ErrNotFound) {
		return worker, nil
	}
	return worker, err
}
