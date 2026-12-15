package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// BeginRuntimeUpgrade is called before the engine publishes any listeners or
// recovers ordinary account switches. From here on, only the selected release
// may complete an interrupted replacement. Normal restarts touch no runtime.
func (s *Store) BeginRuntimeUpgrade(ctx context.Context, major int, artifact string) ([]private.Activation, error) {
	var sources []private.Activation
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var installed, count int
		var data []byte
		if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT value FROM meta WHERE key='runtime_major'),'0'),(SELECT count(*) FROM provider_activations),(SELECT value FROM meta WHERE key='runtime_upgrade')`).Scan(&installed, &count, &data); err != nil {
			return err
		}
		var plan runtimeUpgrade
		if len(data) != 0 {
			if err := json.Unmarshal(data, &plan); err != nil {
				return err
			}
		}
		if major == installed && !plan.Started {
			if len(data) > 0 {
				_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key='runtime_upgrade'`)
				return err
			}
			return nil
		}
		if count == 0 && installed < major && !plan.Started {
			_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key,value) VALUES('runtime_major',?)`, strconv.Itoa(major))
			return err
		}
		if plan.Ticket.From != installed || plan.Ticket.To != major || plan.Ticket.Artifact != artifact || len(plan.Sources) != count || count == 0 {
			return errors.New("provider pins require a prepared runtime upgrade for this exact build")
		}
		if !plan.Started {
			p, err := runtimePreview(ctx, tx, major)
			if err != nil {
				return err
			}
			if err := p.verifyStopped(plan.Ticket); err != nil {
				return err
			}
			for i, row := range p.activations {
				if row.Activation != plan.Sources[i] {
					return ErrAdmissionStale
				}
			}
			plan.Started = true
			raw, err := json.Marshal(plan)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='runtime_upgrade'`, string(raw)); err != nil {
				return err
			}
		}
		sources = plan.Sources
		return nil
	})
	return sources, err
}

// Use the activation rows as the journal for each switch. The plan remains
// until every old generation has a verified, same-account successor.
func (s *Store) FinishRuntimeUpgrade(ctx context.Context, major int, artifact string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var plan runtimeUpgrade
		var data []byte
		if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='runtime_upgrade'`).Scan(&data); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &plan); err != nil {
			return err
		}
		if !plan.Started || plan.Ticket.To != major || plan.Ticket.Artifact != artifact {
			return ErrAdmissionStale
		}
		targets := map[contract.AccountProvider]int64{}
		for _, source := range plan.Sources {
			row, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", source.Provider))
			if err != nil {
				return err
			}
			if !row.Serving() || row.Account != source.Account || row.Generation <= source.Generation {
				return ErrAdmissionStale
			}
			targets[row.Provider] = row.Generation
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_checkpoints`); err != nil {
			return err
		}
		for _, c := range plan.Checkpoints {
			if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_checkpoints(session,agent,generation,profile,target,summary) VALUES(?,?,?,?,?,?)`, c.Session, c.Agent, c.Generation, c.Profile, targets[c.Provider], c.Summary); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key,value) VALUES('runtime_major',?),('runtime_install',?)`, strconv.Itoa(major), plan.Ticket.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN ('runtime_upgrade','runtime_fence')`)
		return err
	})
}

// Claim under exactly the same transaction as taking the first real input.
// This is not a new delivery. After claiming, keep the text as the baseline
// for the next planned upgrade, never as a second wake or a native transcript.
func claimRuntimeCheckpoint(ctx context.Context, tx *sql.Tx, session contract.SessionID, agent string, profile contract.ProfileName, prev, next Conversation) (string, error) {
	if prev.Generation == "" || prev.Activation.Account == "" || next.Activation.Generation <= prev.Activation.Generation {
		return "", nil
	}
	prev.Activation.Generation = next.Activation.Generation
	if !prev.Compatible(next.ConversationBinding) {
		return "", nil
	}
	var summary string
	err := tx.QueryRowContext(ctx, `UPDATE runtime_checkpoints SET generation=?,target=0 WHERE session=? AND agent=? AND generation=? AND profile=? AND target=? RETURNING summary`, next.Generation, session, agent, prev.Generation, profile, next.Activation.Generation).Scan(&summary)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return summary, err
}

func (s *Store) VerifyRuntimeUpgrade(ctx context.Context, t RuntimeTicket) error {
	var installed int
	var id string
	if err := s.Read().QueryRowContext(ctx, `SELECT (SELECT value FROM meta WHERE key='runtime_major'),(SELECT value FROM meta WHERE key='runtime_install')`).Scan(&installed, &id); err != nil {
		return err
	}
	if t.ID == "" || installed != t.To || t.ID != id {
		return fmt.Errorf("runtime upgrade ticket was not installed")
	}
	return nil
}
