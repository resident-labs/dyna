package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/contract"
)

// CheckWorkflowArchive runs once before dispatch starts. A store that skipped the
// switch still needs a build that knows how to close crews and notify their roots.
// A closing crew may still have an open turn and reconnect with a new box binary.
func (s *Store) CheckWorkflowArchive(ctx context.Context) error {
	var active bool
	var openCrew contract.SessionID
	if err := s.Read().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE state='running')
		OR EXISTS(SELECT 1 FROM workflow_subscriptions w JOIN subscriptions s ON s.id=w.sub WHERE s.enabled=1),
		COALESCE((SELECT s.id FROM workflow_runs r JOIN sessions s ON s.id=r.session
			WHERE s.closed_at IS NULL LIMIT 1),'')`).Scan(&active, &openCrew); err != nil {
		return err
	}
	if active {
		return errors.New("active workflows v1 runs or subscriptions: start the switch build (973985324a0e) first to retire them, then upgrade")
	}
	if openCrew != "" {
		return fmt.Errorf("workflows v1 crew %s has not finished closing: close it if still open and wait for closure on the switch build (973985324a0e) before upgrading", openCrew)
	}
	return nil
}
