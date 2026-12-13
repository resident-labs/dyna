package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// AgyInventory includes former placements, not just the host of each box now.
// A removed host loses its registration and boxes.host. A deleted room can
// erase its placement events too, so a gap in the log prevents verification.
// For each host retain ready box IDs as witnesses of its namespace history.
func (s *Store) AgyInventory(ctx context.Context) (map[contract.HostName][]contract.BoxID, error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var complete bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=coalesce(max(seq),0) FROM events`).Scan(&complete); err != nil {
		return nil, err
	}
	if !complete {
		return nil, errors.New("cannot verify all historical box hosts: event history has gaps")
	}
	rows, err := tx.QueryContext(ctx, `WITH placements AS (
	  SELECT json_extract(CAST(body AS TEXT),'$.host') AS host, json_extract(CAST(body AS TEXT),'$.box') AS box,
	         json_extract(CAST(body AS TEXT),'$.to') AS state FROM events WHERE type='box.changed'
	)
	SELECT name, '' FROM hosts
	UNION SELECT host, '' FROM room_leftovers
	UNION SELECT host, '' FROM boxes WHERE host IS NOT NULL
	UNION SELECT create_retry_host, '' FROM boxes WHERE create_retry_host!=''
	UNION SELECT host, CASE WHEN state='ready' THEN nullif(box,'') ELSE '' END FROM placements
	  WHERE state='ready' OR (host IS NOT NULL AND host!='' AND state!='pending')
	ORDER BY 1,2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inventory := make(map[contract.HostName][]contract.BoxID)
	for rows.Next() {
		var host contract.HostName
		var id contract.BoxID
		if err := rows.Scan(&host, &id); err != nil || host == "" {
			return nil, errors.New("cannot identify a historical box placement")
		}
		if id == "" {
			inventory[host] = nil
		} else {
			inventory[host] = append(inventory[host], id)
		}
	}
	return inventory, rows.Err()
}
