package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/resident-labs/dyna/contract"
)

// AgentConversation looks up the agent's own generation. A workflow name is scoped
// to its run by AgentTurn.Key; it can never address another run or the advisor.
func (s *Store) AgentConversation(ctx context.Context, session contract.SessionID, key string) (Conversation, error) {
	return agentConversation(ctx, s.Read(), session, key)
}

func agentConversation(ctx context.Context, q sqlQuery, session contract.SessionID, key string) (Conversation, error) {
	var c Conversation
	var raw []byte
	if err := q.QueryRowContext(ctx, `SELECT agent,generation,binding,workspace FROM agent_conversations WHERE session=? AND name=?`, session, key).Scan(&c.Turn, &c.Generation, &raw, &c.Workspace); err != nil {
		return c, err
	}
	err := json.Unmarshal(raw, &c.ConversationBinding)
	return c, err
}

// An agent runs under a live parent turn OR a current workflow attempt. Its own
// turn pin is the agent ID, never the parent turn (which can have many agents).
const activeAgent = ` FROM agents a JOIN sessions s ON s.id=a.session
 JOIN boxes b ON b.session=s.id JOIN box_workspaces w ON w.box=b.id
 LEFT JOIN turns t ON t.id=a.turn AND t.session=a.session
 LEFT JOIN wf_runs r ON r.id=a.run AND r.session=a.session
 LEFT JOIN wf_nodes n ON n.run=r.id AND n.key=a.node AND n.agent=a.id
 WHERE a.session=? AND a.id=? AND a.state='running' AND s.state='open'
 AND b.state='ready' AND w.generation=? AND w.generation<>''
 AND ((a.run='' AND t.id IS NOT NULL AND t.ended_at IS NULL) OR
 (r.state IN ('running','idle') AND n.kind='agent' AND n.state='running'))`

func (s *Store) CheckAgentConversation(ctx context.Context, session contract.SessionID, key, generation, workspace string, agent contract.AgentID) error {
	var one int
	return s.Read().QueryRowContext(ctx, `SELECT 1`+activeAgent+` AND EXISTS (
 SELECT 1 FROM agent_conversations c WHERE c.session=a.session AND c.name=? AND c.agent=a.id AND c.generation=? AND c.workspace=w.generation)`, session, agent, workspace, key, generation).Scan(&one)
}

// AgentWorkOn counts the provider the agent actually uses, independently of its
// parent. A persistent workflow waiting for inbox items is not in-flight work.
func (s *Store) AgentWorkOn(ctx context.Context, provider contract.AccountProvider) (int, error) {
	var count int
	err := s.Read().QueryRowContext(ctx, `SELECT count(*) FROM agent_conversations c JOIN agents a ON c.agent=a.id WHERE c.provider=? AND a.state='running'`, provider).Scan(&count)
	return count, err
}

var ErrAgentPlacement = errors.New("the agent and its parent require different compute placements; choose a profile on the same side of the provider migration")

// DispatchAgent verifies the grant from registration and binds the conversation
// after the caller acquires the name. A queued turn cannot replace a busy one.
func (s *Store) DispatchAgent(ctx context.Context, session contract.SessionID, req contract.AgentDispatchRequest, generation string, admission Admission, harness contract.Harness, compactTokens int) (Conversation, error) {
	turn := req.Turn
	key := turn.Key()
	c := Conversation{ConversationBinding: ConversationBinding{Model: admission.Model, Activation: admission.Activation, CompactTokens: compactTokens, Harness: harness}, Turn: contract.TurnID(turn.ID), Workspace: req.Workspace}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := s.CheckAdmission(ctx, tx, admission); err != nil {
			return err
		}
		var parent contract.TurnID
		var run contract.WorkflowRunID
		var node, name string
		var profile contract.ProfileName
		var computeOnly bool
		if err := tx.QueryRowContext(ctx, `SELECT (w.conversations AND b.harness=''),a.turn,a.run,a.node,coalesce(n.name,a.name),coalesce(n.profile,(SELECT advisor_profile FROM rooms WHERE id=s.room AND s.parent IS NULL))`+activeAgent, session, turn.ID, req.Workspace).Scan(&computeOnly, &parent, &run, &node, &name, &profile); err != nil {
			return err
		}
		if computeOnly != (admission.Activation.Provider != "") {
			return ErrAgentPlacement
		}
		if parent != turn.Turn || run != turn.Run || node != turn.Node || profile != turn.Profile.Name || profile != admission.Profile || profile == "" || turn.Conversation != nil {
			return ErrTurnConflict
		}
		readOnly := true
		dir := ""
		if run == "" {
			if name != "advisor" || turn.Name != name || !turn.Persist || turn.Post || len(turn.Schema) != 0 {
				return ErrTurnConflict
			}
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=? AND turn=? AND seq=?`, session, parent, turn.Delivery).Scan(&one); err != nil {
				return err
			}
			c.ToolPolicy = "advisor"
		} else {
			if err := tx.QueryRowContext(ctx, `SELECT dir,read_only FROM agent_grants WHERE agent=?`, turn.ID).Scan(&dir, &readOnly); err != nil {
				return err
			}
			if turn.Persist != (name != "") || !turn.Post || turn.Delivery != 0 || turn.Orient {
				return ErrTurnConflict
			}
			if name == "" {
				name = "node-" + node[:min(16, len(node))]
			}
			if name != turn.Name {
				return ErrTurnConflict
			}
			c.ToolPolicy = "workflow"
			if readOnly {
				c.ToolPolicy = "workflow-read"
			}
		}
		tools := contract.AgentTools
		if readOnly {
			tools = contract.AgentReadOnlyTools
		}
		if !slices.Equal(turn.Tools, tools) || turn.Dir != dir {
			return ErrTurnConflict
		}
		prev, err := agentConversation(ctx, tx, session, key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A second dispatch for the same provider turn is ambiguous, even if
		// compute reconnected. Do not replay a prompt that may have taken effect.
		if prev.Turn == c.Turn && prev.Activation.Provider != "" {
			return ErrTurnConflict
		}
		if prev.Turn != "" && prev.Turn != c.Turn && prev.Workspace == c.Workspace {
			var busy bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND state='running')`, prev.Turn).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return ErrTurnConflict
			}
		}
		if prev.Generation != "" && prev.Compatible(c.ConversationBinding) && (turn.Persist || prev.Turn == c.Turn) {
			c.Generation = prev.Generation
		} else {
			c.Generation = generation
			if turn.Persist && prev.Turn != "" {
				c.Recovery = fmt.Sprintf("Fresh model conversation. Your previous agent turn was %s. Check the workspace before repeating work; ask your parent for earlier results if needed.", prev.Turn)
			}
		}
		raw, err := json.Marshal(c.ConversationBinding)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_conversations(session,name,agent,generation,binding,workspace,provider) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(session,name) DO UPDATE SET agent=excluded.agent,generation=excluded.generation,binding=excluded.binding,workspace=excluded.workspace,provider=excluded.provider`, session, key, turn.ID, c.Generation, raw, c.Workspace, c.Activation.Provider)
		return err
	})
	return c, err
}

// AgentWorkdir returns the frozen workflow grant's directory, or the owning
// session's checkout for the advisor. Missing workflow grants never default.
func (s *Store) AgentWorkdir(ctx context.Context, session contract.SessionID, id contract.AgentID) (string, error) {
	var dir string
	err := s.Read().QueryRowContext(ctx, `SELECT CASE WHEN a.run='' THEN '/box/work/'||s.repo ELSE g.dir END FROM agents a JOIN sessions s ON s.id=a.session LEFT JOIN agent_grants g ON g.agent=a.id WHERE a.session=? AND a.id=?`, session, id).Scan(&dir)
	return dir, err
}
