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
	return queryAll(ctx, s.Read(), func(row scanner) (contract.Event, error) { return scanEvent(row) }, runtimeHistory, session, generation)
}

// The generation is its first turn's ID. Start there, not at the beginning of
// session history. Pick candidate deliveries before touching event bodies. Keep
// a separate owner window even when a flood of other messages followed it.
const runtimeHistory = `WITH scope AS MATERIALIZED (
 SELECT s.room,t.started_seq AS first,coalesce((SELECT seq FROM events INDEXED BY events_session_clear
 WHERE type='session.cleared' AND json_extract(CAST(body AS TEXT),'$.session')=?1 ORDER BY seq DESC LIMIT 1),0) AS cleared
 FROM sessions s JOIN session_conversations c ON c.session=s.id JOIN turns t ON t.id=c.generation
 WHERE s.id=?1 AND c.generation=?2 AND t.session=?1),
inputs AS MATERIALIZED (
 SELECT d.seq,d.reply_target_kind AS target,d.surface FROM scope
 CROSS JOIN turns t INDEXED BY turns_session_started CROSS JOIN deliveries d INDEXED BY deliveries_by_turn
 WHERE t.session=?1 AND t.started_seq>=max(scope.first,scope.cleared+1) AND t.ended_at IS NOT NULL
 AND d.to_kind='session' AND d.to_id=?1 AND d.turn=t.id AND d.seq>scope.cleared AND d.state='read'
 AND d.surface IN ('feed','dm','card','session','discord')),
owner_inputs AS (SELECT seq FROM inputs WHERE target='owner' OR surface IN ('dm','card') ORDER BY seq DESC LIMIT 4),
recent AS (SELECT seq FROM inputs ORDER BY seq DESC LIMIT 16),
ends AS (` + runtimeSent + `'turn.ended' ORDER BY seq DESC LIMIT 6),
posts AS (` + runtimeSent + `'post.created' ORDER BY seq DESC LIMIT 8),
cross_room AS (` + runtimeSent + `'post.sent' ORDER BY seq DESC LIMIT 2),
services AS (` + runtimeSent + `'service.sent' ORDER BY seq DESC LIMIT 2)
SELECT seq,id,at,room,type,from_kind,from_id,body FROM events
 WHERE seq IN (SELECT seq FROM owner_inputs UNION ALL SELECT seq FROM recent UNION ALL SELECT seq FROM ends
 UNION ALL SELECT seq FROM posts UNION ALL SELECT seq FROM cross_room UNION ALL SELECT seq FROM services)
 AND type IN ('post.created','question.answered','discord.message','turn.ended','post.sent','service.sent')
 ORDER BY seq DESC`

// One index seek per type. Searching by turn interval instead can walk other
// rooms' events for the entire duration of a long turn.
const runtimeSent = `SELECT seq FROM events INDEXED BY events_sender_type
 WHERE room=(SELECT room FROM scope) AND from_kind='session' AND from_id=?1
 AND seq>(SELECT max(first,cleared) FROM scope) AND type=`

// RuntimeTranscripts seeks to the current generation in the (session,path)
// index. As in Transcripts, insertion order breaks ties across native files.
func (s *Store) RuntimeTranscripts(ctx context.Context, session contract.SessionID, generation string) ([]contract.TranscriptFile, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (f contract.TranscriptFile, err error) {
		err = row.Scan(&f.Path, &f.Bytes)
		return
	}, `SELECT path,acked FROM transcript_offsets WHERE session=? AND path GLOB ? AND acked>0 ORDER BY rowid DESC`, session, "conversations/"+generation+"/*.jsonl")
}

// RuntimeAgentHistory returns only completed attempts for this persistent agent.
// Workflow turns have no delivery sequence. If a clear and an attempt share a
// millisecond, omit the ambiguous attempt rather than carrying cleared history.
func (s *Store) RuntimeAgentHistory(ctx context.Context, session contract.SessionID, agent contract.AgentID, key string) ([]TranscriptTurnRange, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (r TranscriptTurnRange, err error) {
		err = row.Scan(&r.Turn, &r.Path, &r.Start, &r.End)
		return
	}, runtimeAgentHistory, session, agent, key)
}

const runtimeAgentHistory = `WITH latest AS MATERIALIZED (
 SELECT a.id,a.transcript,a.start_offset,a.session,a.run,a.started_at,a.rowid AS pos
 FROM agents a INDEXED BY agents_run
 WHERE a.session=?1 AND a.run<>'' AND a.state='completed' AND (a.run,a.name)=(
 SELECT p.run,p.name FROM agents p JOIN agent_conversations c ON c.agent=p.id AND c.session=p.session
 WHERE p.session=?1 AND p.id=?2 AND c.name=?3)
 AND a.started_at>coalesce((SELECT at FROM events INDEXED BY events_session_clear WHERE type='session.cleared'
 AND json_extract(CAST(body AS TEXT),'$.session')=?1 ORDER BY seq DESC LIMIT 1),0)
 ORDER BY a.started_at DESC,a.rowid DESC LIMIT 4)
SELECT a.id,a.transcript,a.start_offset,
 min(o.acked,coalesce((SELECT min(n.start_offset) FROM agents n INDEXED BY agents_run
 WHERE n.run<>'' AND n.run=a.run AND n.session=a.session AND n.transcript=a.transcript AND n.start_offset>a.start_offset),o.acked))
 FROM latest a JOIN transcript_offsets o ON o.session=a.session AND o.path=a.transcript
 ORDER BY a.started_at DESC,a.pos DESC`
