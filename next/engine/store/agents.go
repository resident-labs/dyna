package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// AgentRunning is the state of an agent turn that has not ended. An ended one has its turn's outcome.
const AgentRunning = "running"

// Agent is one turn of an in-box agent, filed under the parent turn that asked, or under the workflow run and node it runs
// for, which need no turn of the session. Its steps lie in Transcript, from byte Offset, in the parent session's transcript files.
type Agent struct {
	ID         contract.AgentID
	Session    contract.SessionID
	Turn       contract.TurnID // empty for a run's agent
	Run        contract.WorkflowRunID
	Node       string
	Name       string
	State      string
	Transcript string
	Offset     int64
	Started    time.Time
	Ended      time.Time
	Usage      contract.Usage
}

const agentColumns = "id,session,turn,run,node,name,state,transcript,start_offset,started_at,ended_at,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens"

func scanAgent(row interface{ Scan(...any) error }) (Agent, error) {
	var a Agent
	var started, ended int64
	err := row.Scan(&a.ID, &a.Session, &a.Turn, &a.Run, &a.Node, &a.Name, &a.State, &a.Transcript, &a.Offset, &started, &ended, &a.Usage.Model, &a.Usage.InputTokens, &a.Usage.OutputTokens, &a.Usage.CacheReadTokens, &a.Usage.CacheWriteTokens)
	a.Started = time.UnixMilli(started)
	if ended != 0 {
		a.Ended = time.UnixMilli(ended)
	}
	return a, err
}

// AgentFile records where the agent's turn begins in its session's transcript, once the box has opened it. A workflow agent that
// a box restart moved to another place reads its progress from there.
func (s *Store) AgentFile(ctx context.Context, session contract.SessionID, id contract.AgentID, transcript string, offset int64) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET progress_offset=0 WHERE agent=?1 AND (run,key)=(SELECT run,node FROM agents WHERE id=?1 AND session=?2 AND run!='' AND (transcript!=?3 OR start_offset!=?4))", id, session, transcript, offset); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE agents SET transcript=?,start_offset=? WHERE id=? AND session=?", transcript, offset, id, session)
		return err
	})
}

// EndAgent records the end of a running agent turn. A turn that already ended keeps its first end.
func (s *Store) EndAgent(ctx context.Context, session contract.SessionID, ended contract.AgentEndedRequest, at time.Time) (bool, error) {
	// Keep exactly the wire answer, not the authenticated quota signal.
	answer := ended
	answer.ModelRetryAfterSeconds = 0
	result, err := json.Marshal(answer)
	if err != nil {
		return false, err
	}
	var changed bool
	err = s.Write(ctx, func(tx *sql.Tx) error {
		id, outcome, usage := ended.ID, ended.Outcome, ended.Usage
		res, err := tx.ExecContext(ctx, `UPDATE agents SET state=?,result=?,ended_at=?,model=?,input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=? WHERE id=? AND session=? AND state=?
 AND (run='' OR EXISTS (SELECT 1 FROM wf_nodes n WHERE n.run=agents.run AND n.key=agents.node AND n.agent=agents.id))`,
			outcome, string(result), at.UnixMilli(), usage.Model, usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, id, session, AgentRunning)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		if ended.QuotaAccount != "" {
			served := private.Activation{Provider: ended.QuotaProvider, Account: ended.QuotaAccount, Generation: ended.QuotaGeneration}
			if err := s.recordACPLimit(ctx, tx, served, ended.QuotaRoom, at, ended.ModelRetryAfterSeconds); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM agent_conversations WHERE session=? AND agent=? AND (? OR name LIKE 'once-%')", session, id, ended.Abandoned)
		return err
	})
	return changed, err
}

// Agent reads one agent turn by its ID.
func (s *Store) Agent(ctx context.Context, id contract.AgentID) (Agent, error) {
	return scanAgent(s.Read().QueryRowContext(ctx, "SELECT "+agentColumns+" FROM agents WHERE id=?", id))
}

// WorkflowAgentVia reads a worker's post address only if the node still belongs to this agent attempt.
func (s *Store) WorkflowAgentVia(ctx context.Context, a Agent) (contract.WorkflowVia, error) {
	via := contract.WorkflowVia{Run: a.Run, Node: a.Node}
	err := s.Read().QueryRowContext(ctx, `SELECT r.name,n.label,n.item FROM wf_nodes n JOIN wf_runs r ON r.id=n.run
 WHERE n.run=? AND n.key=? AND n.agent=? AND r.session=?`, a.Run, a.Node, a.ID, a.Session).Scan(&via.Name, &via.Label, &via.Item)
	return via, err
}

// AgentRange is where the agent's turn lies in its transcript file: from its start to the start of the next agent turn in the same file, or to
// the end of what the engine holds (nil).
func (s *Store) AgentRange(ctx context.Context, a Agent) (TranscriptTurnRange, error) {
	r := TranscriptTurnRange{Turn: a.Turn, Path: a.Transcript, Start: a.Offset}
	var next sql.NullInt64
	err := s.Read().QueryRowContext(ctx, "SELECT MIN(start_offset) FROM agents WHERE session=? AND transcript=? AND start_offset>?", a.Session, a.Transcript, a.Offset).Scan(&next)
	if next.Valid {
		r.End = &next.Int64
	}
	return r, err
}

// RunningLegacyAgents lists unfinished calls from older boxes, never a workflow run's agents.
func (s *Store) RunningLegacyAgents(ctx context.Context, session contract.SessionID) ([]Agent, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (Agent, error) { return scanAgent(rows) }, "SELECT "+agentColumns+" FROM agents WHERE session=? AND run='' AND state=? ORDER BY started_at", session, AgentRunning)
}
