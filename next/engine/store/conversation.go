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

// ProviderDemand estimates the next generation's worker demand from the
// last real bindings of open sessions and workflow agents. A sizing hint
// only: it neither admits work nor authorizes a switch.
func (s *Store) ProviderDemand(ctx context.Context, provider contract.AccountProvider) (int, error) {
	var n int
	err := s.Read().QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM session_conversations c JOIN sessions s ON s.id=c.session
  WHERE s.state='open' AND json_extract(CAST(c.binding AS TEXT),'$.Activation.Provider')=?1) +
 (SELECT count(*) FROM agent_conversations c JOIN sessions s ON s.id=c.session
  WHERE s.state='open' AND c.provider=?1)`, provider).Scan(&n)
	return n, err
}

// ConversationBinding is the engine's decision, not input from the native runtime.
// Effort, context window and compaction trigger apply to this turn without changing ownership.
type ConversationBinding struct {
	Model      contract.ModelChoice
	Harness    contract.Harness
	Activation private.Activation
	ToolPolicy string
	// A persistent named agent can outlive its workflow node history.
	AgentProfile  contract.ProfileName `json:",omitempty"`
	CompactTokens int
	// Preflight belongs to this turn and worker process, not the model choice.
	Preflight RuntimePreflight `json:",omitempty"`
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
	AgentDir  string // the attempt’s workspace directory, set only by a checked agent grant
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

// CheckConversation reads, in one snapshot, whether the runtime conversation c may still act for pin, and returns its
// session and current conversation. c's activation must still serve, its session must be open in c.Room, and c's generation,
// workspace, activation and model must be the session's current conversation on the box's current compute workspace. A pin
// adds what it acts for: a turn must be the active one on a box ready for conversations, or for a direct tool invocation one
// that failed or was lost, and a delivery needs its turn and
// an input that turn took; an output needs a turn this generation and workspace received, ended or not; a handoff needs
// the generation's outstanding, unexpired request in a room that is not paused. A stale conversation or pin is
// sql.ErrNoRows, and an activation that no longer serves is ErrConversationHeld.
func (s *Store) CheckConversation(ctx context.Context, c private.Conversation, pin private.Pin) (Session, Conversation, error) {
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Session{}, Conversation{}, err
	}
	defer tx.Rollback()
	return checkConversation(ctx, tx, c, pin)
}

// checkConversation is CheckConversation inside the caller's transaction, for a write that must act on what it checked.
func checkConversation(ctx context.Context, q sqlQuery, c private.Conversation, pin private.Pin) (Session, Conversation, error) {
	serves, err := activationServes(ctx, q, c.Activation)
	if err != nil {
		return Session{}, Conversation{}, err
	}
	if !serves {
		return Session{}, Conversation{}, ErrConversationHeld
	}
	session, err := readSession(ctx, q, c.Session)
	if err != nil {
		return session, Conversation{}, err
	}
	if session.Room != c.Room || session.Closing {
		return session, Conversation{}, sql.ErrNoRows
	}
	if c.Agent != "" {
		current, err := checkAgentConversation(ctx, q, session, c, pin)
		return session, current, err
	}
	current, err := sessionConversation(ctx, q, c.Session)
	if err != nil {
		return session, current, err
	}
	var workspace string
	var box contract.BoxState
	if err := q.QueryRowContext(ctx, "SELECT w.generation,b.state FROM box_workspaces w JOIN boxes b ON b.id=w.box WHERE w.box=? AND b.harness='' AND w.conversations AND w.generation<>''", session.Box).Scan(&workspace, &box); err != nil {
		return session, current, err
	}
	// A turn's work needs its box ready; a direct tool, which runs in the engine, needs only that the box still be this one.
	ready := box == contract.BoxReady || pin.Invocation != "" && (box == contract.BoxFailed || box == contract.BoxLost)
	if current.Generation != c.Generation || current.Workspace != c.Workspace || workspace != c.Workspace || current.Activation != c.Activation || current.Model.Provider != c.Model.Provider || current.Model.ID != c.Model.ID {
		return session, current, sql.ErrNoRows
	}
	var one int
	switch {
	case pin.Output != "":
		err = q.QueryRowContext(ctx, `SELECT 1 FROM turn_conversations c JOIN turns t ON t.id=c.turn WHERE t.session=? AND c.turn=? AND c.generation=? AND c.workspace=?`, c.Session, pin.Output, c.Generation, c.Workspace).Scan(&one)
	case pin.Handoff != "":
		err = q.QueryRowContext(ctx, `SELECT 1 FROM session_handoffs h JOIN rooms r ON r.id=? WHERE h.session=? AND h.generation=? AND h.request=? AND h.summary IS NULL AND h.expires>? AND h.carrier='' AND r.paused_at IS NULL`, c.Room, c.Session, c.Generation, pin.Handoff, time.Now().UnixMilli()).Scan(&one)
	case pin.Turn != "" || pin.Delivery != 0 || pin.Invocation != "":
		if pin.Turn == "" || pin.Turn != session.Turn || pin.Turn != current.Turn || !ready {
			return session, current, sql.ErrNoRows
		}
		if pin.Delivery != 0 {
			err = q.QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=? AND turn=? AND seq=? AND state IN ('taken','read')`, c.Session, pin.Turn, pin.Delivery).Scan(&one)
		}
	}
	return session, current, err
}

var (
	ErrWorkspaceChanged = errors.New("workspace changed while a conversation turn was open")
	ErrConversationHeld = errors.New("the active turn's provider no longer serves this conversation")
)

// ConversationPlan is the registry snapshot for the next turn. The store
// checks the session profile and activation in the write that takes its inputs.
type ConversationPlan struct {
	Binding           ConversationBinding
	HandoffGeneration string // hint for private summaries, not a worker admission
	Admission         Admission
	ReplayOnly        bool // resume an existing turn without taking new inputs
}

// SessionDispatch is either a turn, an idle wait for the retiring conversation,
// or no work. Only the transaction that claims a summary returns Ask.
type SessionDispatch struct {
	LostRuntime    private.Activation // pending recovery still faces this dead generation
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
	next.Preflight = RuntimeWaiting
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
			if !clear && !d.retiring {
				summary, err := claimRuntimeCheckpoint(ctx, tx, session, "", d.Admission.Profile, prev, c)
				if err != nil {
					return err
				}
				if summary != "" {
					c.Summary = summary
					target, err := json.Marshal(next)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO session_handoffs(session,generation,request,target,expires,summary,carrier) VALUES(?,?,'runtime-upgrade',?,0,?,?)`, session, prev.Generation, target, summary, c.Generation); err != nil {
						return err
					}
				}
			}
			if d.retiring {
				c.Summary = d.summary
				if _, err := tx.ExecContext(ctx, `UPDATE session_handoffs SET carrier=?,summary=? WHERE session=? AND generation=?`, c.Generation, c.Summary, session, prev.Generation); err != nil {
					return err
				}
			}
			if !clear {
				var err error
				c.Recovery, err = recoveryNotice(ctx, tx, session, prev.Workspace, c.Workspace, jobs)
				if err != nil {
					return err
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

func recoveryNotice(ctx context.Context, tx *sql.Tx, session contract.SessionID, previous, workspaceID string, jobs int) (string, error) {
	var cursor contract.TurnID
	if err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE session=? AND ended_at IS NOT NULL ORDER BY started_seq DESC LIMIT 1`, session).Scan(&cursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if cursor == "" {
		return "", nil
	}
	workspace := "Same workspace."
	if previous == "" || previous != workspaceID {
		workspace = "The box restarted or its previous identity is unknown. Old local job handles may be lost; check the workspace."
	}
	return fmt.Sprintf("Fresh model conversation. Same Dyna session. %s Last turn: %s. Outstanding jobs reported: %d. Run `dyna transcript --limit 5` to read the latest task and results, check jobs, and continue from the first unfinished step. Do not repeat completed actions.", workspace, cursor, jobs), nil
}
