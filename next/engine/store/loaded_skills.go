package store

import (
	"context"
	"database/sql"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// RememberSkill records a complete read only while its turn still owns this
// conversation. Reading an already restored skill must not remove its section.
func (s *Store) RememberSkill(ctx context.Context, c private.Conversation, turn contract.TurnID, name string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, _, err := checkConversation(ctx, tx, c, private.Pin{Turn: turn}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO loaded_skills(session,name,pending_generation) VALUES(?,?,?) ON CONFLICT DO NOTHING`, c.Session, name, c.Generation)
		return err
	})
}

// LoadedSkills omits reads still present as tool results in this generation.
// Compaction moves those names into the live prompt for subsequent requests.
func (s *Store) LoadedSkills(ctx context.Context, c private.Conversation, compact bool) ([]string, error) {
	if compact {
		if err := s.Write(ctx, func(tx *sql.Tx) error {
			if _, _, err := checkConversation(ctx, tx, c, private.Pin{}); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE loaded_skills SET pending_generation='' WHERE session=? AND pending_generation=?`, c.Session, c.Generation)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return listIDs[string](ctx, s.read, `SELECT name FROM loaded_skills WHERE session=? AND pending_generation<>? ORDER BY name`, c.Session, c.Generation)
}
