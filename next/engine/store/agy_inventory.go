package store

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/contract"
)

// AgyInventory joins surviving box witnesses to the open registrations.
// Only a ready host on the registered route can answer. The ledger, never
// event continuity, determines which registrations must be inspected.
func (s *Store) AgyInventory(ctx context.Context) (map[int64][]contract.BoxID, error) {
	rows, err := s.Read().QueryContext(ctx, `WITH placements AS (
	  SELECT json_extract(CAST(body AS TEXT),'$.host') AS host, json_extract(CAST(body AS TEXT),'$.box') AS box,
	         json_extract(CAST(body AS TEXT),'$.to') AS state FROM events WHERE type='box.changed'
	), witnesses(host,box) AS (
	  SELECT name, '' FROM hosts
	  UNION SELECT host, '' FROM room_leftovers
	  UNION SELECT host, box FROM retained_boxes
	  UNION SELECT host, '' FROM boxes WHERE host IS NOT NULL
	  UNION SELECT create_retry_host, '' FROM boxes WHERE create_retry_host!=''
	  UNION SELECT host, CASE WHEN state='ready' THEN nullif(box,'') ELSE '' END FROM placements
	    WHERE state='ready' OR (host IS NOT NULL AND host!='' AND state!='pending')
	) SELECT r.id,w.box FROM witnesses w
	  LEFT JOIN hosts h ON h.name=w.host AND h.state='ready'
	  LEFT JOIN host_registrations r ON r.host=h.name AND r.ssh=h.ssh AND r.closed_at=0
	  ORDER BY 1,2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inventory := make(map[int64][]contract.BoxID)
	for rows.Next() {
		var registration int64
		var id contract.BoxID
		if err := rows.Scan(&registration, &id); err != nil {
			return nil, errors.New("cannot identify an open registration for a box placement")
		}
		if id == "" {
			inventory[registration] = nil
		} else {
			inventory[registration] = append(inventory[registration], id)
		}
	}
	return inventory, rows.Err()
}
