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

// CheckConversation reads, in one snapshot, whether the runtime conversation c may still act for pin, and returns its
// session and current conversation. c's activation must still serve, its session must be open in c.Room, and c's generation,
// workspace, activation and model must be the session's current conversation on the box's current compute workspace. A pin
// adds what it acts for: a turn must be the active one on a box ready for conversations, and a delivery needs its turn and
// an input that turn took; an output needs a turn this generation and workspace received, ended or not; a handoff needs
// the generation's outstanding, unexpired request in a room that is not paused. A stale conversation or pin is
// sql.ErrNoRows, and an activation that no longer serves is ErrAdmissionStale.
func (s *Store) CheckConversation(ctx context.Context, c private.Conversation, pin private.Pin, now time.Time) (Session, Conversation, error) {
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Session{}, Conversation{}, err
	}
	defer tx.Rollback()
	serves, err := activationServes(ctx, tx, c.Activation)
	if err != nil {
		return Session{}, Conversation{}, err
	}
	if !serves {
		return Session{}, Conversation{}, ErrAdmissionStale
	}
	session, err := readSession(ctx, tx, c.Session)
	if err != nil {
		return session, Conversation{}, err
	}
	if session.Room != c.Room || session.Closing {
		return session, Conversation{}, sql.ErrNoRows
	}
	// An in-box agent's conversation answers to its own grant, which this check does not read yet.
	if c.Agent != "" {
		return session, Conversation{}, sql.ErrNoRows
	}
	current, err := sessionConversation(ctx, tx, c.Session)
	if err != nil {
		return session, current, err
	}
	var workspace string
	var ready bool
	if err := tx.QueryRowContext(ctx, "SELECT w.generation,w.conversations AND b.state='ready' FROM box_workspaces w JOIN boxes b ON b.id=w.box WHERE w.box=?", session.Box).Scan(&workspace, &ready); err != nil {
		return session, current, err
	}
	if current.Generation != c.Generation || current.Workspace != c.Workspace || workspace != c.Workspace || current.Activation != c.Activation || current.Model.Provider != c.Model.Provider || current.Model.ID != c.Model.ID {
		return session, current, sql.ErrNoRows
	}
	var one int
	switch {
	case pin.Output != "":
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM turn_conversations c JOIN turns t ON t.id=c.turn WHERE t.session=? AND c.turn=? AND c.generation=? AND c.workspace=?`, c.Session, pin.Output, c.Generation, c.Workspace).Scan(&one)
	case pin.Handoff != "":
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM session_handoffs h JOIN rooms r ON r.id=? WHERE h.session=? AND h.generation=? AND h.request=? AND h.summary IS NULL AND h.expires>? AND h.carrier='' AND r.paused_at IS NULL`, c.Room, c.Session, c.Generation, pin.Handoff, now.UnixMilli()).Scan(&one)
	case pin.Turn != "" || pin.Delivery != 0:
		if pin.Turn == "" || pin.Turn != session.Turn || pin.Turn != current.Turn || !ready {
			return session, current, sql.ErrNoRows
		}
		if pin.Delivery != 0 {
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM deliveries WHERE to_kind='session' AND to_id=? AND turn=? AND seq=? AND state IN ('taken','read')`, c.Session, pin.Turn, pin.Delivery).Scan(&one)
		}
	}
	return session, current, err
}

// ResolveConversation runs under the dispatch transaction. It must not acquire
// the profile registry lock or perform IO: the caller holds a registry snapshot.
type ResolveConversation func(contract.ProfileName) (ConversationBinding, error)

// SessionDispatch is either a turn, an idle wait for the retiring conversation,
// or no work. Only the transaction that claims a summary returns Ask.
type SessionDispatch struct {
	Turn         contract.TurnID
	Inputs       []FeedInput
	Conversation Conversation
	Ask          *contract.HandoffAsk
	WaitUntil    time.Time
}

type conversationDispatch struct {
	SessionDispatch
	resolve  ResolveConversation
	live     string
	retiring bool
	summary  string
}

// DispatchConversation binds a turn and takes its inputs in the same commit.
// A replay uses the decision already made, even if that profile is now gone.
func (s *Store) DispatchConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay, stale bool, live string, resolve ResolveConversation) (SessionDispatch, error) {
	var terminals map[contract.SessionID]bool
	if stale {
		terminals = s.openTerminals([]contract.SessionID{session})
	}
	d := conversationDispatch{resolve: resolve, live: live}
	active, inputs, _, err := s.dispatch(ctx, session, turn, started, replay, terminals, &d)
	d.Turn, d.Inputs = active, inputs
	return d.SessionDispatch, err
}

func (d *conversationDispatch) start(ctx context.Context, tx *sql.Tx, session contract.SessionID, turn contract.TurnID, profile contract.ProfileName, clear bool) error {
	next, err := d.resolve(profile)
	if err != nil {
		return err
	}
	prev, err := sessionConversation(ctx, tx, session)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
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
