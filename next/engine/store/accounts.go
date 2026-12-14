package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// AccountBinding keeps the private proxy identity inside the engine.
type AccountBinding = private.AccountBinding

// Accounts lists accounts and their private proxy bindings.
func (s *Store) Accounts(ctx context.Context) ([]AccountBinding, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT a.id,a.provider,a.label,a.proxy_id,r.room,r.preferred FROM accounts a LEFT JOIN (SELECT account,room,0 AS preferred FROM account_rooms UNION ALL SELECT account,room,1 FROM account_prefs) r ON r.account=a.id ORDER BY a.id,r.room`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []AccountBinding{}
	for rows.Next() {
		var binding AccountBinding
		account := &binding.Account
		var room sql.NullString
		var preferred sql.NullBool
		if err := rows.Scan(&account.ID, &account.Provider, &account.Label, &binding.ProxyID, &room, &preferred); err != nil {
			return nil, err
		}
		if len(accounts) == 0 || accounts[len(accounts)-1].Account.ID != account.ID {
			account.State = contract.AccountUnknown
			account.Rooms = []contract.RoomID{}
			account.Preferred = []contract.RoomID{}
			accounts = append(accounts, binding)
		}
		last := &accounts[len(accounts)-1].Account
		switch {
		case !room.Valid:
		case preferred.Bool:
			last.Preferred = append(last.Preferred, contract.RoomID(room.String))
		default:
			last.Rooms = append(last.Rooms, contract.RoomID(room.String))
		}
	}
	return accounts, rows.Err()
}

// AccountProxyID returns a private binding for internal proxy operations.
func (s *Store) AccountProxyID(ctx context.Context, id contract.AccountID) (string, error) {
	var proxyID string
	err := s.read.QueryRowContext(ctx, "SELECT proxy_id FROM accounts WHERE id=?", id).Scan(&proxyID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return proxyID, err
}

// ProxyAccount is the account bound to a proxy credential.
type ProxyAccount struct {
	ID       contract.AccountID
	Label    string
	Provider contract.AccountProvider
}

// AccountOfProxyID is the account bound to a proxy credential.
func (s *Store) AccountOfProxyID(ctx context.Context, proxyID string) (ProxyAccount, error) {
	var account ProxyAccount
	err := s.read.QueryRowContext(ctx, "SELECT id,label,provider FROM accounts WHERE proxy_id=?", proxyID).Scan(&account.ID, &account.Label, &account.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return ProxyAccount{}, ErrNotFound
	}
	return account, err
}

// RemoveAccount deletes a row after its proxy credential is gone.
func (s *Store) RemoveAccount(ctx context.Context, id contract.AccountID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM accounts WHERE id=?", id)
		return err
	})
}

// AccountRoom is the room whose root hears account notices; none means every root.
func (s *Store) AccountRoom(ctx context.Context) (contract.RoomID, error) {
	var room contract.RoomID
	err := s.read.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='account_room'").Scan(&room)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return room, err
}

func (s *Store) SetAccountRoom(ctx context.Context, room contract.RoomID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES('account_room',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", room)
		return err
	})
}

// WarnSignIns tells the account room's root (every root without one), once, of each account whose sign-in renewal was
// refused. The warning stands until the account shows up among serving, so a usage read every few minutes and an engine
// restart repeat nothing.
func (s *Store) WarnSignIns(ctx context.Context, refused []contract.AccountFailed, serving []contract.AccountID, at time.Time) error {
	if len(refused) == 0 && len(serving) == 0 {
		return nil
	}
	room, err := s.AccountRoom(ctx)
	if err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range serving {
			if _, err := tx.ExecContext(ctx, "DELETE FROM signin_warnings WHERE account=?", id); err != nil {
				return err
			}
		}
		for _, failed := range refused {
			result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO signin_warnings(account) SELECT id FROM accounts WHERE id=?", failed.AccountID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			if err := s.alertRoots(ctx, tx, failed, at, true, "", room); err != nil {
				return err
			}
		}
		return nil
	})
}

// RenameAccount changes an account's label. A label is only a display name: two
// accounts may share one, and nothing joins on it.
func (s *Store) RenameAccount(ctx context.Context, id contract.AccountID, label string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE accounts SET label=? WHERE id=?", label, id)
		return noRows(result, err, ErrNotFound)
	})
}

// BindAccount associates an opaque account with a private proxy credential.
func (s *Store) BindAccount(ctx context.Context, id contract.AccountID, proxyID string, provider contract.AccountProvider, label string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "INSERT INTO accounts(id,proxy_id,provider,label) SELECT ?,id,?,? FROM proxy_auths WHERE id=?", id, provider, label, proxyID)
		return noRows(result, err, sql.ErrNoRows)
	})
}

// ErrPreferUnserved refuses a preference for a room the account's allowlist excludes.
var ErrPreferUnserved = errors.New("a preferred room must be one the account serves")

// SetAccountRooms replaces the allowlist and the rooms that prefer the account in one
// transaction, so a preference never outlives the allowlist entry it needs.
func (s *Store) SetAccountRooms(ctx context.Context, account contract.AccountID, rooms, preferred []contract.RoomID) error {
	if len(rooms) > 0 && slices.ContainsFunc(preferred, func(room contract.RoomID) bool { return !slices.Contains(rooms, room) }) {
		return ErrPreferUnserved
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var id contract.AccountID
		if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=?", account).Scan(&id); err != nil {
			return err
		}
		for table, list := range map[string][]contract.RoomID{"account_rooms": rooms, "account_prefs": preferred} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE account=?", account); err != nil {
				return err
			}
			for _, room := range list {
				if err := refuseNewWork(ctx, tx, room); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(account,room) VALUES(?,?)", account, room); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

const activeAccount = `EXISTS (SELECT 1 FROM provider_activations p WHERE p.provider=a.provider AND p.account=a.id AND p.state='active')`
const discoverableAccount = `(NOT EXISTS (SELECT 1 FROM provider_activations p WHERE p.provider=a.provider) OR ` + activeAccount + `)`
const allowedInRoom = `(NOT EXISTS (SELECT 1 FROM account_rooms r WHERE r.account=a.id) OR EXISTS (SELECT 1 FROM account_rooms r WHERE r.account=a.id AND r.room=?))`

// EligibleAccountProxyIDs includes credentials the owner can discover and pin before activation.
func (s *Store) EligibleAccountProxyIDs(ctx context.Context, room contract.RoomID) ([]string, error) {
	return s.accountProxyIDs(ctx, `SELECT a.proxy_id FROM accounts a WHERE `+discoverableAccount+` AND `+allowedInRoom+` ORDER BY a.id`, room)
}

// ActiveAccountProxyIDs restricts voice and model-backed search to activated accounts allowed in the room.
func (s *Store) ActiveAccountProxyIDs(ctx context.Context, room contract.RoomID) ([]string, error) {
	return s.accountProxyIDs(ctx, `SELECT a.proxy_id FROM accounts a WHERE `+activeAccount+` AND `+allowedInRoom+` ORDER BY a.id`, room)
}

// ServingAccountProxyIDs lists credentials for the owner's model catalog, including unactivated providers.
func (s *Store) ServingAccountProxyIDs(ctx context.Context) ([]string, error) {
	return s.accountProxyIDs(ctx, `SELECT a.proxy_id FROM accounts a WHERE `+discoverableAccount+` ORDER BY a.id`)
}

// PreferredAccountProxyIDs lists the credentials a room prefers. The proxy tries them
// first among the eligible ones.
func (s *Store) PreferredAccountProxyIDs(ctx context.Context, room contract.RoomID) ([]string, error) {
	return s.accountProxyIDs(ctx, `SELECT a.proxy_id FROM accounts a JOIN account_prefs p ON p.account=a.id WHERE p.room=? ORDER BY a.id`, room)
}

func (s *Store) accountProxyIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
