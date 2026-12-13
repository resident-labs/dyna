package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// ConversationBinding is the engine's decision, not input from the native runtime.
// Effort and the compaction trigger apply to this turn, but don't change ownership.
type ConversationBinding struct {
	Model         contract.ModelChoice
	Harness       contract.Harness
	Activation    private.Activation
	ToolPolicy    string
	CompactTokens int
}

// Compatible reports whether both bindings may use the same native conversation.
func (b ConversationBinding) Compatible(next ConversationBinding) bool {
	return b.Model.ID == next.Model.ID && b.Model.Provider == next.Model.Provider &&
		b.Harness == next.Harness && b.ToolPolicy == next.ToolPolicy && b.Activation == next.Activation
}

// Conversation names exactly one generation and its most recent dispatch. Only
// ConversationStart is sent to an agent. Workspace identifies the compute process
// at dispatch, not the place where the provider keeps the native conversation.
type Conversation struct {
	ConversationBinding
	contract.ConversationStart
	Turn      contract.TurnID
	Workspace string
}

func (s *Store) SessionConversation(ctx context.Context, session contract.SessionID) (Conversation, error) {
	return sessionConversation(ctx, s.Read(), session)
}

func sessionConversation(ctx context.Context, q sqlQuery, session contract.SessionID) (Conversation, error) {
	var c Conversation
	var raw []byte
	if err := q.QueryRowContext(ctx, `SELECT c.turn,c.generation,c.binding,c.recovery,c.workspace,coalesce(h.summary,'') FROM session_conversations c
 LEFT JOIN session_handoffs h ON h.session=c.session AND h.carrier=c.generation AND h.carrier<>'' WHERE c.session=?`, session).Scan(&c.Turn, &c.Generation, &raw, &c.Recovery, &c.Workspace, &c.Summary); err != nil {
		return c, err
	}
	err := json.Unmarshal(raw, &c.ConversationBinding)
	return c, err
}

// BoxWorkspace returns the compute incarnation, not the conversation generation.
func (s *Store) BoxWorkspace(ctx context.Context, box contract.BoxID) (string, error) {
	var workspace string
	err := s.Read().QueryRowContext(ctx, "SELECT generation FROM box_workspaces WHERE box=? AND generation<>''", box).Scan(&workspace)
	return workspace, err
}

// CheckTurnDelivery verifies the receipt was assigned to the pinned turn.
func (s *Store) CheckTurnDelivery(ctx context.Context, session contract.SessionID, turn contract.TurnID, delivery contract.DeliverySeq) error {
	var one int
	return s.Read().QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=? AND turn=? AND seq=? AND state IN ('taken','read')`, session, turn, delivery).Scan(&one)
}

// CheckTurnConversation proves who received this turn, including after it
// ended. Only the idempotent output path may use this instead of an active pin.
func (s *Store) CheckTurnConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, generation, workspace string) error {
	var one int
	return s.Read().QueryRowContext(ctx, `SELECT 1 FROM turn_conversations c JOIN turns t ON t.id=c.turn
 WHERE t.session=? AND c.turn=? AND c.generation=? AND c.workspace=?`, session, turn, generation, workspace).Scan(&one)
}

// CheckConversation fences an operation against both a stale conversation and a
// replacement box. The receiving process independently checks its workspace nonce.
func (s *Store) CheckConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, generation, workspace string) error {
	var one int
	return s.Read().QueryRowContext(ctx, `SELECT 1 FROM session_conversations c
 JOIN turns t ON t.id=c.turn AND t.session=c.session
 JOIN boxes b ON b.session=c.session JOIN box_workspaces w ON w.box=b.id
 WHERE c.session=? AND c.turn=? AND c.generation=? AND c.workspace=? AND w.generation=c.workspace
 AND c.generation<>'' AND c.workspace<>'' AND w.conversations AND b.state='ready' AND t.ended_at IS NULL`, session, turn, generation, workspace).Scan(&one)
}

var (
	ErrWorkspaceChanged = errors.New("workspace changed while a conversation turn was open")
	ErrConversationHeld = errors.New("the active turn's provider no longer serves this conversation")
)

// ConversationPlan is the registry snapshot for the next turn. The store
// checks the session profile and activation in the write that takes its inputs.
type ConversationPlan struct {
	Profile   contract.ProfileName
	Binding   ConversationBinding
	Live      string
	Admission *Admission
}

// SessionDispatch is either a turn, an idle wait for the retiring conversation,
// or no work. Only the transaction that claims a summary returns Ask.
type SessionDispatch struct {
	TextOnlyModels []contract.TextOnlyModel
	Turn           contract.TurnID
	Inputs         []FeedInput
	Conversation   Conversation
	Ask            *contract.HandoffAsk
	WaitUntil      time.Time
}

type conversationDispatch struct {
	SessionDispatch
	ConversationPlan
	retiring bool
	summary  string
}

func (d *conversationDispatch) start(ctx context.Context, tx *sql.Tx, session contract.SessionID, turn contract.TurnID, prev Conversation, clear bool) error {
	next := d.Binding
	c := Conversation{ConversationBinding: next, Turn: turn}
	var capable bool
	var jobs int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(w.generation,''),coalesce(w.conversations,0),s.shell_jobs FROM sessions s JOIN boxes b ON b.session=s.id LEFT JOIN box_workspaces w ON w.box=b.id WHERE s.id=?`, session).Scan(&c.Workspace, &capable, &jobs); err != nil {
		return err
	}
	if (!capable || c.Workspace == "") && next.Activation.Account != "" {
		return errors.New("runtime dispatch requires a conversation-aware workspace")
	}
	if capable && c.Workspace != "" {
		if !clear && !d.retiring && prev.Generation != "" && prev.Compatible(next) {
			c.ConversationStart = prev.ConversationStart
		} else {
			// The first turn ID is unique even when a session goes A -> B -> A.
			c.Generation = string(turn)
			if d.retiring {
				c.Summary = d.summary
				if _, err := tx.ExecContext(ctx, `UPDATE session_handoffs SET carrier=?,summary=? WHERE session=? AND generation=?`, c.Generation, c.Summary, session, prev.Generation); err != nil {
					return err
				}
			}
			if !clear {
				var cursor contract.TurnID
				if err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE session=? AND ended_at IS NOT NULL ORDER BY started_seq DESC LIMIT 1`, session).Scan(&cursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if cursor != "" {
					workspace := "Same workspace."
					if prev.Workspace == "" || prev.Workspace != c.Workspace {
						workspace = "The box restarted or its previous identity is unknown. Old local job handles may be lost; check the workspace."
					}
					c.Recovery = fmt.Sprintf("Fresh model conversation. Same Dyna session. %s Last turn: %s. Outstanding jobs reported: %d. Use transcript to read the latest task and results, check jobs, and continue from the first unfinished step. Do not repeat completed actions.", workspace, cursor, jobs)
				}
			}
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES(?,?,?,?,?,?)
 ON CONFLICT(session) DO UPDATE SET turn=excluded.turn,generation=excluded.generation,binding=excluded.binding,recovery=excluded.recovery,workspace=excluded.workspace`, session, turn, c.Generation, raw, c.Recovery, c.Workspace); err != nil {
		return err
	}
	d.Conversation = c
	return nil
}
