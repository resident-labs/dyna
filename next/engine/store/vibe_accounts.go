package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// VibeAccount is an added Vibe account: an opaque id and a label. Its sign-in is a private directory named by the id.
type VibeAccount struct {
	ID      contract.AccountID
	Label   string
	Created time.Time
}

// VibeAccounts lists the added Vibe accounts, oldest first.
func (s *Store) VibeAccounts(ctx context.Context) ([]VibeAccount, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT id,label,created FROM vibe_accounts ORDER BY created,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var accounts []VibeAccount
	for rows.Next() {
		var account VibeAccount
		var created int64
		if err := rows.Scan(&account.ID, &account.Label, &created); err != nil {
			return nil, err
		}
		account.Created = time.UnixMilli(created)
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

// VibeAccountExists says whether id names an added Vibe account.
func (s *Store) VibeAccountExists(ctx context.Context, id contract.AccountID) (exists bool, err error) {
	err = s.read.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM vibe_accounts WHERE id=?)", id).Scan(&exists)
	return exists, err
}

// NewVibeAccountID is a fresh opaque id for an added Vibe account. It is also the name of the stored sign-in directory.
func NewVibeAccountID() (contract.AccountID, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return contract.AccountID("vibe_" + hex.EncodeToString(raw[:])), nil
}

// AddVibeAccount records an added account under an id the caller chose with NewVibeAccountID.
func (s *Store) AddVibeAccount(ctx context.Context, id contract.AccountID, label string, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO vibe_accounts(id,label,created) VALUES(?,?,?)", id, label, now.UnixMilli())
		return err
	})
}

// RenameVibeAccount changes an added account's label, or returns ErrNotFound.
func (s *Store) RenameVibeAccount(ctx context.Context, id contract.AccountID, label string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE vibe_accounts SET label=? WHERE id=?", label, id)
		return noRows(result, err, ErrNotFound)
	})
}

// RemoveVibeAccount deletes an added account's row, or returns ErrNotFound. The sign-in directory is the caller's.
func (s *Store) RemoveVibeAccount(ctx context.Context, id contract.AccountID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM vibe_accounts WHERE id=?", id)
		return noRows(result, err, ErrNotFound)
	})
}
