package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// ErrToolNotGranted refuses a direct tool claim of a conversation whose role runs no Dyna tools.
var ErrToolNotGranted = errors.New("this conversation's role runs no Dyna tools")

// ClaimRuntimeTool claims one Dyna tool invocation of turn for the engine to run itself, once. It checks c and turn as
// CheckConversation does, in the write that claims: a session's turn may claim on a failed or lost box too, since the
// engine runs the tool with no compute, but never on a changed workspace, a closing session or an activation that no longer
// serves. The session's own conversation and a workflow agent's run Dyna tools; any other role is ErrToolNotGranted. It is
// false for an invocation already claimed, or once turn is sealed. A claim lasts while turn is active, so an invocation
// claimed before an engine restart is not run again after it.
func (s *Store) ClaimRuntimeTool(ctx context.Context, c private.Conversation, turn contract.TurnID, invocation string) (bool, error) {
	if invocation == "" {
		return false, errors.New("a direct tool claim names its invocation")
	}
	key := sha256.Sum256([]byte(invocation))
	var claimed bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		_, current, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn, Invocation: invocation})
		if err != nil {
			return err
		}
		if c.Agent == "" && current.ToolPolicy != "dyna-v1" || c.Agent != "" && current.ToolPolicy != "workflow" && current.ToolPolicy != "workflow-read" {
			return ErrToolNotGranted
		}
		if err := checkTaskAdmission(ctx, tx, c.Session); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO runtime_tool_claims(turn,invocation) SELECT ?1,?2 WHERE NOT EXISTS (SELECT 1 FROM runtime_tool_claims WHERE turn=?1 AND invocation=x'') ON CONFLICT DO NOTHING`, turn, key[:])
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		claimed = n == 1
		return err
	})
	return claimed, err
}

// SealRuntimeTools ends turn's direct tool claims: no invocation of it is claimed after. It seals only a turn still open, the
// session's active turn or one of its running agent attempts, since an ended one claims nothing anyway; sealing again does
// nothing.
func (s *Store) SealRuntimeTools(ctx context.Context, session contract.SessionID, turn contract.TurnID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runtime_tool_claims(turn,invocation) SELECT ?2,x'' WHERE EXISTS (SELECT 1 FROM turns WHERE id=?2 AND session=?1 AND ended_at IS NULL) OR EXISTS (SELECT 1 FROM agents WHERE id=?2 AND session=?1 AND state='running') ON CONFLICT DO NOTHING`, session, turn)
		return err
	})
}
