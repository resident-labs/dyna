package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// AgyUse is the historical sign-in and switch record, not serving authority.
type AgyUse struct {
	// Active is the last account recorded by a legacy or governed switch.
	Active contract.AccountID
	// Held says a legacy switch was left unfinished.
	Held bool
	// Target is the account the held switch is moving to, and StuckHost the host it stopped at, when it did.
	Target    contract.AccountID
	StuckHost contract.HostName
}

// AgyUse reads the active account and the switch state.
func (s *Store) AgyUse(ctx context.Context) (AgyUse, error) {
	var use AgyUse
	err := s.read.QueryRowContext(ctx, "SELECT active,held,target,stuck_host FROM agy_account").Scan(&use.Active, &use.Held, &use.Target, &use.StuckHost)
	if errors.Is(err, sql.ErrNoRows) {
		return AgyUse{}, nil
	}
	return use, err
}

// agyRow makes sure the one agy_account row exists.
func agyRow(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO agy_account(one) VALUES(1) ON CONFLICT DO NOTHING")
	return err
}

// AgyAccountInUse says the account is the active one or a held switch's target: its token file is in use.
func (s *Store) AgyAccountInUse(ctx context.Context, id contract.AccountID) (bool, error) {
	use, err := s.AgyUse(ctx)
	return err == nil && (use.Active == id || use.Held && use.Target == id), err
}
