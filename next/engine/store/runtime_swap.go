package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// OpenForEngine is the only production engine open. Reject a stale or
// missing plan before touching the schema. Once the commit has reached disk,
// this exact binary can recover even a crash during schema migration.
func OpenForEngine(ctx context.Context, dir string, major int, artifact string) (*Store, error) {
	return open(dir, floorVersion, floorCommit, nil, func(db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := commitRuntimeUpgrade(ctx, tx, major, artifact); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `PRAGMA synchronous=NORMAL`)
		return err
	})
}

func commitRuntimeUpgrade(ctx context.Context, tx *sql.Tx, major int, artifact string) error {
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
	return nil
}

// RuntimeUpgradeSources returns only the committed work, before any normal
// engine recovery. Do not touch existing pins on an ordinary restart.
func (s *Store) RuntimeUpgradeSources(ctx context.Context, major int, artifact string) ([]private.Activation, error) {
	var raw []byte
	if err := s.Read().QueryRowContext(ctx, `SELECT (SELECT value FROM meta WHERE key='runtime_upgrade')`).Scan(&raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var plan runtimeUpgrade
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	if !plan.Started || plan.Ticket.To != major || plan.Ticket.Artifact != artifact {
		return nil, ErrAdmissionStale
	}
	return plan.Sources, nil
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
		receipt, err := json.Marshal(runtimeInstall{ID: plan.Ticket.ID, Targets: targets})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key,value) VALUES('runtime_major',?),('runtime_install',?)`, strconv.Itoa(major), string(receipt)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN ('runtime_upgrade','runtime_fence')`)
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

type runtimeInstall struct {
	ID      string
	Targets map[contract.AccountProvider]int64
}

func (s *Store) VerifyRuntimeUpgrade(ctx context.Context, t RuntimeTicket) (ProviderActivations, error) {
	var installed int
	var data []byte
	var receipt runtimeInstall
	if err := s.Read().QueryRowContext(ctx, `SELECT (SELECT value FROM meta WHERE key='runtime_major'),(SELECT value FROM meta WHERE key='runtime_install')`).Scan(&installed, &data); err != nil {
		return ProviderActivations{}, err
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return ProviderActivations{}, err
	}
	if t.ID == "" || installed != t.To || t.ID != receipt.ID {
		return ProviderActivations{}, fmt.Errorf("runtime upgrade ticket was not installed")
	}
	snapshot, err := s.ProviderActivations(ctx)
	if err != nil {
		return snapshot, err
	}
	if !maps.EqualFunc(receipt.Targets, snapshot.Providers, func(gen int64, row ProviderActivation) bool { return row.Serving() && row.Generation == gen }) {
		return snapshot, ErrAdmissionStale
	}
	return snapshot, nil
}
