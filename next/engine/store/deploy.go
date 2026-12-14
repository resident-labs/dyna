package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// A DeployHost pins one full registration for the lifetime of a staging unit.
// Neither the host name nor the SSH route is unique across registrations.
type DeployHost struct {
	Name         contract.HostName
	SSH          string
	registration int64
	storeID      string
}

// DeployHosts takes a read-only snapshot without opening a Store, migrating it
// or taking the engine lock. Before first install or the v148 ledger migration
// there is nothing we can safely pin; leave installation to the new engine.
func DeployHosts(ctx context.Context, data string) ([]DeployHost, error) {
	if _, err := os.Stat((box.Layout{Data: data}).Store()); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return deployHosts(ctx, data, "")
}

// Current reopens the live database before each attempt, including the first.
// No database connection is held while the helper talks to a host.
func (h DeployHost) Current(ctx context.Context, data string) (bool, error) {
	hosts, err := deployHosts(ctx, data, h.Name)
	return len(hosts) == 1 && hosts[0] == h, err
}

func deployHosts(ctx context.Context, data string, name contract.HostName) ([]DeployHost, error) {
	db, err := sql.Open("sqlite", "file:"+url.PathEscape((box.Layout{Data: data}).Store())+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Retries can cross the engine upgrade. Read the role history available
	// in this snapshot, not the schema the helper started on.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil || version < 148 {
		return nil, err
	}
	query := `SELECT h.name,h.ssh,r.id,(SELECT value FROM meta WHERE key='store_id')
		FROM hosts h JOIN host_registrations r ON r.host=h.name AND r.ssh=h.ssh
		WHERE r.closed_at=0 AND r.ssh!='' AND h.state='ready' AND h.exec_only=0
		AND NOT EXISTS (SELECT 1 FROM hosts a WHERE a.ssh=h.ssh AND a.exec_only)`
	if version >= 154 {
		query += ` AND NOT EXISTS (SELECT 1 FROM host_registrations a WHERE a.ssh=h.ssh AND a.exec_only_seen=1)`
	}
	var args []any
	if name != "" {
		query += ` AND h.name=?`
		args = append(args, name)
	}
	return queryAll(ctx, tx, func(rows scanner) (h DeployHost, err error) {
		err = rows.Scan(&h.Name, &h.SSH, &h.registration, &h.storeID)
		return
	}, query+` ORDER BY h.name`, args...)
}
