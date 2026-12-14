package store

import (
	"context"
	"database/sql"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// AgyWorkspaces requires stable idle ownership for initial inspection. After
// verification even a closing, failed or detached allocation must let the
// host reprove itself. Existing retentions still have to match their digest.
func (s *Store) AgyWorkspaces(ctx context.Context, host contract.HostName) (out box.AgyWorkspaces, err error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agy_cutover WHERE one=1 AND state='verified')`).Scan(&out.Verified); err != nil {
		return out, err
	}
	if out.Verified {
		ids, err := listIDs[contract.BoxID](ctx, tx, "SELECT box FROM retained_boxes WHERE host=? AND digest!=''", host)
		if err != nil {
			return out, err
		}
		out.Retained = make(map[contract.BoxID]bool, len(ids))
		for _, id := range ids {
			out.Retained[id] = true
		}
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.session,b.state,b.want,b.updated_at,b.launch_gen,s.handoff,
 b.harness='agy' AND b.launch_gen<s.handoff
 FROM boxes b JOIN sessions s ON s.id=b.session
 WHERE b.host=? AND s.closed_at IS NULL AND s.shell_jobs=0
 AND b.state='stopped' AND b.want='stop'
 AND NOT EXISTS(SELECT 1 FROM turns t WHERE t.session=s.id AND t.ended_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM runtime_workers w WHERE w.session=s.id)
 AND NOT EXISTS(SELECT 1 FROM room_leftovers l WHERE l.box=b.id)
 AND NOT EXISTS(SELECT 1 FROM retained_boxes r WHERE r.box=b.id)`, host)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Owners = map[contract.BoxID]box.AgyWorkspace{}
	for rows.Next() {
		var w box.AgyWorkspace
		if err := rows.Scan(&w.Box, &w.Session, &w.State, &w.Want, &w.Updated, &w.Launch, &w.Handoff, &w.BindOnly); err != nil {
			return out, err
		}
		out.Owners[w.Box] = w
	}
	return out, rows.Err()
}
