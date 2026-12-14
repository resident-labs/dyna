package store

import (
	"context"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// AgyWorkspaces qualifies only this host's idle allocations, never cleanup
// debt. Once verified, allow the first wake to reach its guarded namespace
// operation: a reproof can run after the session has requested a start.
func (s *Store) AgyWorkspaces(ctx context.Context, host contract.HostName) (map[contract.BoxID]box.AgyWorkspace, error) {
	rows, err := s.Read().QueryContext(ctx, `SELECT b.id,b.session,b.state,b.want,b.updated_at,b.launch_gen,s.handoff,
 b.harness='agy' AND b.launch_gen<s.handoff
 FROM boxes b JOIN sessions s ON s.id=b.session
 WHERE b.host=? AND s.closed_at IS NULL AND s.shell_jobs=0
 AND ((b.state='stopped' AND b.want='stop') OR
      (b.state IN ('stopped','pending','creating','starting') AND b.want='run'
       AND EXISTS(SELECT 1 FROM agy_cutover WHERE one=1 AND state='verified')))
 AND NOT EXISTS(SELECT 1 FROM turns t WHERE t.session=s.id AND t.ended_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM runtime_workers w WHERE w.session=s.id)
 AND NOT EXISTS(SELECT 1 FROM room_leftovers l WHERE l.box=b.id)
 AND NOT EXISTS(SELECT 1 FROM retained_boxes r WHERE r.box=b.id)`, host)

	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[contract.BoxID]box.AgyWorkspace{}
	for rows.Next() {
		var w box.AgyWorkspace
		if err := rows.Scan(&w.Box, &w.Session, &w.State, &w.Want, &w.Updated, &w.Launch, &w.Handoff, &w.BindOnly); err != nil {
			return nil, err
		}
		out[w.Box] = w
	}
	return out, rows.Err()
}
