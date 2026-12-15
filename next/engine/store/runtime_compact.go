package store

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// RuntimeHistory returns settled events newest first. TurnStarted.Inputs names
// what was offered, including inputs later handed back, and omits steers. Use
// the final delivery assignment instead. A cleared input can still be assigned
// to a later turn for reply routing, so bound the event itself by the clear.
func (s *Store) RuntimeHistory(ctx context.Context, session contract.SessionID, generation string) ([]contract.Event, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (contract.Event, error) { return scanEvent(row) }, `
WITH boundary AS (SELECT coalesce(max(seq),0) AS cleared FROM events
 WHERE type='session.cleared' AND json_extract(CAST(body AS TEXT),'$.session')=?1),
inputs AS NOT MATERIALIZED (
 SELECT d.seq, e.from_kind='owner' OR (e.type='discord.message' AND json_extract(e.body,'$.owner')=1) AS owner
 FROM deliveries d JOIN events e ON e.seq=d.seq JOIN turn_conversations c ON c.turn=d.turn
 WHERE d.to_kind='session' AND d.to_id=?1 AND d.state='read' AND c.generation=?2
 AND d.seq>(SELECT cleared FROM boundary) AND e.type IN ('post.created','question.answered','discord.message','turn.ended')
 AND e.from_id<>?1),
owner_inputs AS (SELECT seq FROM inputs WHERE owner ORDER BY seq DESC LIMIT 4),
other_inputs AS (SELECT seq FROM inputs WHERE NOT owner ORDER BY seq DESC LIMIT 4),
ends AS (SELECT e.seq FROM events e JOIN turn_conversations c ON c.turn=json_extract(e.body,'$.turn')
 WHERE e.room=(SELECT room FROM sessions WHERE id=?1) AND e.from_kind='session' AND e.from_id=?1
 AND e.type='turn.ended' AND e.seq>(SELECT cleared FROM boundary) AND c.generation=?2 ORDER BY e.seq DESC LIMIT 6)
SELECT seq,id,at,room,type,from_kind,from_id,body FROM events
 WHERE seq IN (SELECT seq FROM owner_inputs UNION ALL SELECT seq FROM other_inputs UNION ALL SELECT seq FROM ends)
 ORDER BY seq DESC`, session, generation)
}

// RuntimeAgentHistory returns only completed attempts for this persistent agent.
// Workflow turns have no delivery sequence. If a clear and an attempt share a
// millisecond, omit the ambiguous attempt rather than carrying cleared history.
func (s *Store) RuntimeAgentHistory(ctx context.Context, session contract.SessionID, agent contract.AgentID) ([]Agent, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (Agent, error) { return scanAgent(row) },
		`SELECT `+agentColumns+` FROM agents WHERE session=?1 AND run<>'' AND state='completed'
 AND (run,name)=(SELECT run,name FROM agents WHERE session=?1 AND id=?2)
 AND started_at>coalesce((SELECT at FROM events WHERE type='session.cleared'
 AND json_extract(CAST(body AS TEXT),'$.session')=?1 ORDER BY seq DESC LIMIT 1),0)
 ORDER BY started_at DESC,rowid DESC LIMIT 4`, session, agent)
}
