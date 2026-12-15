package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// AgentConversation looks up the agent's own generation. A workflow name is scoped
// to its run by AgentTurn.Key; it can never address another run.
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

// AgentComputeWorkspace is the compute process holding the effects of this
// provider attempt. It survives an engine restart. Never join another attempt,
// a local agent, or a replacement box that cannot know what the old one ran.
func (s *Store) AgentComputeWorkspace(ctx context.Context, session contract.SessionID, id contract.AgentID) (string, error) {
	var workspace string
	var current bool
	err := s.Read().QueryRowContext(ctx, `SELECT c.workspace, EXISTS(SELECT 1 FROM boxes b
 JOIN box_workspaces w ON w.box=b.id WHERE b.session=c.session AND w.generation=c.workspace)
 FROM agent_conversations c WHERE c.session=? AND c.agent=? AND c.provider<>''`, session, id).Scan(&workspace, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && !current {
		return "", ErrWorkspaceChanged
	}
	return workspace, err
}

// The node can still be waiting for delivery of an already settled answer.
const currentAgent = ` FROM agents a JOIN sessions s ON s.id=a.session
 JOIN boxes b ON b.session=s.id JOIN box_workspaces w ON w.box=b.id
 JOIN wf_runs r ON r.id=a.run AND r.session=a.session
 JOIN wf_nodes n ON n.run=r.id AND n.key=a.node AND n.agent=a.id
 WHERE a.session=? AND a.id=? AND s.state='open'
 AND b.state='ready' AND w.generation=? AND w.generation<>''
 AND r.state IN ('running','idle') AND n.kind='agent' AND n.state='running'`

const activeAgent = currentAgent + ` AND a.state='running'`

// CheckSessionWorkspace verifies that session is open and workspace is its current ready box generation.
func (s *Store) CheckSessionWorkspace(ctx context.Context, session contract.SessionID, workspace string) (Session, bool, error) {
	if session == "" || workspace == "" {
		return Session{}, false, nil
	}
	var exists bool
	err := s.Read().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sessions s
		JOIN boxes b ON b.session=s.id
		JOIN box_workspaces w ON w.box=b.id
		WHERE s.id=? AND s.state='open' AND b.state='ready' AND w.generation=? AND w.generation<>''
	)`, session, workspace).Scan(&exists)
	if err != nil || !exists {
		return Session{}, false, err
	}
	sess, err := s.Session(ctx, session)
	if err != nil {
		return Session{}, false, err
	}
	return sess, true, nil
}

// CheckMCPAgent verifies that id is a currently running workflow agent on session's current
// ready workspace and returns its authoritative read_only grant from agent_grants.
func (s *Store) CheckMCPAgent(ctx context.Context, session contract.SessionID, id contract.AgentID, workspace string) (readOnly bool, ok bool, err error) {
	if session == "" || id == "" || workspace == "" {
		return false, false, nil
	}
	err = s.Read().QueryRowContext(ctx, `SELECT g.read_only FROM agents a
 JOIN sessions s ON s.id=a.session
 JOIN boxes b ON b.session=s.id JOIN box_workspaces w ON w.box=b.id
 JOIN wf_runs r ON r.id=a.run AND r.session=a.session
 JOIN wf_nodes n ON n.run=r.id AND n.key=a.node AND n.agent=a.id
 JOIN agent_grants g ON g.agent=a.id
 WHERE a.session=? AND a.id=? AND a.state='running'
 AND s.state='open' AND b.state='ready' AND w.generation=? AND w.generation<>''
 AND r.state IN ('running','idle') AND n.kind='agent' AND n.state='running'`, session, id, workspace).Scan(&readOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return readOnly, err == nil, err
}

// AgentDispatched checks the current attempt and workspace even for a retry
// that will only read a cached result. A local binding can be read again;
// a provider binding without its in-memory relay must not be replayed.
func (s *Store) AgentDispatched(ctx context.Context, session contract.SessionID, req contract.AgentDispatchRequest) (bool, error) {
	var dispatched bool
	err := s.Read().QueryRowContext(ctx, `SELECT a.state!='running' OR EXISTS(
 SELECT 1 FROM agent_conversations c WHERE c.session=a.session AND c.agent=a.id AND c.provider<>'')`+currentAgent+`
 AND r.id=? AND n.key=?`, session, req.Turn.ID, req.Workspace, req.Turn.Run, req.Turn.Node).Scan(&dispatched)
	return dispatched, err
}

// AgentWorkOn counts the provider the agent actually uses, independently of its
// parent. A persistent workflow waiting for inbox items is not in-flight work.
func (s *Store) AgentWorkOn(ctx context.Context, provider contract.AccountProvider) (int, error) {
	var count int
	err := s.Read().QueryRowContext(ctx, `SELECT count(*) FROM agent_conversations c JOIN agents a ON c.agent=a.id WHERE c.provider=? AND a.run<>'' AND a.state='running'`, provider).Scan(&count)
	return count, err
}

var ErrAgentPlacement = errors.New("the agent and its parent require different compute placements; choose a profile on the same side of the provider migration")

// DispatchAgent verifies the grant from registration and binds the conversation
// after the caller acquires the name. A queued turn cannot replace a busy one.
func (s *Store) DispatchAgent(ctx context.Context, session contract.SessionID, req contract.AgentDispatchRequest, generation string, admission Admission, harness contract.Harness, compactTokens int, now time.Time) (Conversation, error) {
	s.dispatchMu.RLock()
	defer s.dispatchMu.RUnlock()
	if s.draining {
		return Conversation{}, context.Canceled
	}
	turn := req.Turn
	key := turn.Key()
	c := Conversation{ConversationBinding: ConversationBinding{Model: admission.Model, Activation: admission.Activation, CompactTokens: compactTokens, Harness: harness}, Turn: contract.TurnID(turn.ID), Workspace: req.Workspace}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return ErrRefreshBusy
		}
		if err := s.CheckAdmission(ctx, tx, admission); err != nil {
			return err
		}
		if limited, err := acpLimited(ctx, tx, admission.Activation, now); err != nil {
			return err
		} else if limited {
			return errors.New("agent provider held: account quota reached")
		}
		var parent contract.TurnID
		var run contract.WorkflowRunID
		var node, name string
		var profile contract.ProfileName
		var computeOnly bool
		if err := tx.QueryRowContext(ctx, `SELECT (w.conversations AND b.harness=''),a.turn,a.run,a.node,n.name,n.profile`+activeAgent, session, turn.ID, req.Workspace).Scan(&computeOnly, &parent, &run, &node, &name, &profile); err != nil {
			return err
		}
		if computeOnly != (admission.Activation.Provider != "") {
			return ErrAgentPlacement
		}
		if parent != turn.Turn || run != turn.Run || node != turn.Node || profile != turn.Profile.Name || profile != admission.Profile || profile == "" || turn.Conversation != nil {
			return ErrTurnConflict
		}
		var readOnly bool
		var dir string
		if err := tx.QueryRowContext(ctx, `SELECT dir,read_only FROM agent_grants WHERE agent=?`, turn.ID).Scan(&dir, &readOnly); err != nil {
			return err
		}
		if turn.Persist != (name != "") || !turn.Post || turn.Delivery != 0 {
			return ErrTurnConflict
		}
		if name == "" {
			name = "node-" + node[:min(16, len(node))]
		}
		if name != turn.Name {
			return ErrTurnConflict
		}
		if turn.Persist {
			c.AgentProfile = profile
		}
		c.ToolPolicy = "workflow"
		tools := contract.AgentTools
		if readOnly {
			c.ToolPolicy = "workflow-read"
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
				summary, err := claimRuntimeCheckpoint(ctx, tx, session, key, profile, prev, c)
				if err != nil {
					return err
				}
				c.Recovery = fmt.Sprintf("Fresh model conversation. Your previous agent turn was %s. Check the workspace before repeating work; ask your parent for earlier results if needed.", prev.Turn)
				if summary != "" {
					c.Recovery += "\n\n" + summary
				}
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

// A workflow agent's turn is its own attempt ID, never its session's turn.
// The session and activation were checked in this same transaction. Even the
// channel and transcript must still belong to the running attempt.
func checkAgentConversation(ctx context.Context, q sqlQuery, session Session, c private.Conversation, pin private.Pin) (Conversation, error) {
	current, err := agentConversation(ctx, q, session.ID, c.Agent)
	if err != nil {
		return current, err
	}
	if pin.Handoff != "" || pin.Output != "" || pin.Delivery != 0 || pin.Turn != "" && pin.Turn != current.Turn || pin.Invocation != "" && pin.Turn == "" ||
		current.Generation != c.Generation || current.Workspace != c.Workspace || current.Activation != c.Activation ||
		current.Model.Provider != c.Model.Provider || current.Model.ID != c.Model.ID {
		return current, sql.ErrNoRows
	}
	err = q.QueryRowContext(ctx, `SELECT g.dir FROM agent_grants g WHERE g.agent=? AND EXISTS (SELECT 1`+activeAgent+`
 AND b.id=? AND w.conversations AND b.harness='')`, current.Turn, session.ID, current.Turn, c.Workspace, session.Box).Scan(&current.AgentDir)
	return current, err
}
