package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// ErrRoomDeleting refuses new work in a room on its way out.
var ErrRoomDeleting = errors.New("room is being deleted")

// RoomOpen returns ErrNotFound for an unknown room and ErrRoomDeleting for one being deleted.
func (s *Store) RoomOpen(ctx context.Context, room contract.RoomID) error {
	return roomOpen(ctx, s.Read(), room)
}

func roomOpen(ctx context.Context, q sqlQuery, room contract.RoomID) error {
	var state, reason string
	if err := q.QueryRowContext(ctx, "SELECT state,reason FROM rooms WHERE id=?", room).Scan(&state, &reason); err != nil {
		return err
	}
	if state == "open" {
		return nil
	}
	if reason != "" {
		return fmt.Errorf("%w: %s", ErrRoomDeleting, reason)
	}
	return ErrRoomDeleting
}

// refuseNewWork checks a write against the deletion in the same transaction. An unknown room is left to the foreign keys.
func refuseNewWork(ctx context.Context, tx *sql.Tx, room contract.RoomID) error {
	if err := roomOpen(ctx, tx, room); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

func listIDs[ID ~string](ctx context.Context, q sqlQuery, query string, args ...any) ([]ID, error) {
	return queryAll(ctx, q, func(rows scanner) (id ID, err error) {
		err = rows.Scan(&id)
		return
	}, query, args...)
}

// OpenRooms lists the rooms that are not being deleted.
func (s *Store) OpenRooms(ctx context.Context) ([]contract.RoomID, error) {
	return listIDs[contract.RoomID](ctx, s.Read(), "SELECT id FROM rooms WHERE state='open' ORDER BY id")
}

// RoomsReadyToDelete lists deleting rooms with no open session and nothing still running.
// Pending operations do not count: the deletion expired them.
func (s *Store) RoomsReadyToDelete(ctx context.Context) ([]contract.RoomID, error) {
	return listIDs[contract.RoomID](ctx, s.Read(), `SELECT r.id FROM rooms r WHERE r.state='deleting'
		AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.room=r.id AND s.closed_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM operations o WHERE o.room=r.id AND o.state IN ('approved','running'))
		AND NOT EXISTS (SELECT 1 FROM hostexec_runs h JOIN grants g ON g.id=h.grant_id WHERE g.room=r.id AND h.ended_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM subscription_runs u WHERE u.room=r.id)
		ORDER BY r.id`)
}

// RoomLimitedError refuses a deletion that would widen a limit. An empty limit means every room, so a limit
// must keep an open room when this one goes. A room being deleted does not count, or two deletions could empty one limit.
// A pool's node does not count either: admission keeps it to the rooms that name its pool, whatever its limit says.
type RoomLimitedError struct{ Limited contract.RoomLimited }

func (e *RoomLimitedError) Error() string {
	var names []string
	for _, account := range e.Limited.Accounts {
		names = append(names, "account "+string(account))
	}
	for _, host := range e.Limited.Hosts {
		names = append(names, "host "+string(host))
	}
	return "this is the only open room of " + strings.Join(names, ", ") + "; change those limits first"
}

func onlyRoomOf(ctx context.Context, tx *sql.Tx, room contract.RoomID) (contract.RoomLimited, error) {
	var limited contract.RoomLimited
	var err error
	limited.Accounts, err = listIDs[contract.AccountID](ctx, tx, "SELECT l.account FROM account_rooms l WHERE l.room=?1 AND NOT EXISTS (SELECT 1 FROM account_rooms o JOIN rooms r ON r.id=o.room WHERE o.account=l.account AND o.room!=?1 AND r.state='open') ORDER BY l.account", room)
	if err != nil {
		return limited, err
	}
	limited.Hosts, err = listIDs[contract.HostName](ctx, tx, "SELECT l.host FROM host_rooms l JOIN hosts h ON h.name=l.host WHERE h.pool='' AND l.room=?1 AND NOT EXISTS (SELECT 1 FROM host_rooms o JOIN rooms r ON r.id=o.room WHERE o.host=l.host AND o.room!=?1 AND r.state='open') ORDER BY l.host", room)
	return limited, err
}

// MarkRoomDeleting records the intent and puts every open session on the close path with discard, in one write.
// The limit check runs in this write, and SetAccountRooms, SetHostRooms and AddHost refuse a deleting room, so no limit can come to depend on the room afterwards.
// Pending operations and archive refs fall due at once, so their own sweeps end them. Those sweeps retry without the room, so an outage cannot hold it.
func (s *Store) MarkRoomDeleting(ctx context.Context, room contract.RoomID, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := roomOpen(ctx, tx, room); err != nil {
			return err
		}
		limited, err := onlyRoomOf(ctx, tx, room)
		if err != nil {
			return err
		}
		if len(limited.Accounts)+len(limited.Hosts) > 0 {
			return &RoomLimitedError{Limited: limited}
		}
		now := event.Time.UnixMilli()
		for _, step := range []string{
			"UPDATE rooms SET state='deleting' WHERE id=?1",
			"UPDATE sessions SET state='closing' WHERE room=?1 AND closed_at IS NULL",
			"UPDATE boxes SET want='discard',due_at=0 WHERE want!='discard' AND session IN (SELECT id FROM sessions WHERE room=?1 AND closed_at IS NULL)",
			"UPDATE hostexec_runs SET stopped='closed' WHERE ended_at IS NULL AND grant_id IN (SELECT id FROM grants WHERE room=?1)",
			"UPDATE operations SET expires_at=?2 WHERE room=?1 AND state='pending'",
		} {
			if _, err := tx.ExecContext(ctx, step, room, now); err != nil {
				return err
			}
		}
		if err := s.withdrawQuestions(ctx, tx, event.Time); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
}

// SetRoomDeleteReason shows why a deletion is held.
func (s *Store) SetRoomDeleteReason(ctx context.Context, room contract.RoomID, reason string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE rooms SET reason=? WHERE id=? AND state='deleting'", reason, room)
		return err
	})
}

// deleteRoom removes rows children first, so the foreign keys hold after each statement. A row is reached through its room,
// its session or its event, since a delivery can cross rooms in either direction. Deleting events and sessions fires
// the triggers that clear post_search and session_search. Archive rows that hold a ref stay until the sweep deletes the ref.
var deleteRoom = []string{
	`DELETE FROM service_feed_messages WHERE service IN (SELECT id FROM services WHERE room=?1)`,
	`DELETE FROM service_outbox WHERE room=?1`,
	`DELETE FROM service_secrets WHERE service IN (SELECT id FROM services WHERE room=?1)`,
	`DELETE FROM services WHERE room=?1`,
	`DELETE FROM subscription_events WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM subscription_where WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM subscription_queue WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM subscription_args WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM subscription_files WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM workflow_subscriptions WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM wf_inbox_subscriptions WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM workflow_queue WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM workflow_state WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM workflow_streaks WHERE sub IN (SELECT id FROM subscriptions WHERE ` + roomSubscriptions + `)`,
	`DELETE FROM subscriptions WHERE ` + roomSubscriptions,
	`DELETE FROM hostexec_runs WHERE grant_id IN (SELECT id FROM grants WHERE room=?1) OR op IN (SELECT id FROM operations WHERE room=?1 OR (by_kind='session' AND by_id IN (SELECT id FROM sessions WHERE room=?1)))`,
	`DELETE FROM client_replays WHERE ref IN (SELECT id FROM sessions WHERE room=?1) OR ref IN (SELECT id FROM operations WHERE room=?1) OR ref IN (SELECT id FROM questions WHERE room=?1) OR (caller_kind='session' AND caller_id IN (SELECT id FROM sessions WHERE room=?1)) OR (method='goal.set' AND ref LIKE ?1||'/%')`,
	`DELETE FROM operations WHERE room=?1 OR (by_kind='session' AND by_id IN (SELECT id FROM sessions WHERE room=?1))`,
	`DELETE FROM grants WHERE room=?1`,
	`DELETE FROM vote_answers WHERE vote IN (SELECT id FROM votes WHERE room=?1)`,
	`DELETE FROM votes WHERE room=?1`,
	`DELETE FROM questions WHERE room=?1`,
	`DELETE FROM deliveries WHERE seq IN (SELECT seq FROM events WHERE room=?1) OR (to_kind='session' AND to_id IN (SELECT id FROM sessions WHERE room=?1))`,
	`DELETE FROM event_files WHERE seq IN (SELECT seq FROM events WHERE room=?1)`,
	// SQLite checks both child tables once per deleted event. Their normal
	// keys start with the recipient or hash. Index seq for this transaction
	// only, so the on-disk schema stays compatible across upgrades.
	`CREATE INDEX room_delete_delivery_seq ON deliveries(seq)`,
	`CREATE INDEX room_delete_file_seq ON event_files(seq)`,
	`DELETE FROM events WHERE room=?1`,
	`DROP INDEX room_delete_file_seq`,
	`DROP INDEX room_delete_delivery_seq`,
	`DELETE FROM agent_grants WHERE agent IN (SELECT id FROM agents WHERE session IN (SELECT id FROM sessions WHERE room=?1))`,
	`DELETE FROM agents WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM deferred_model_turns WHERE turn IN (SELECT t.id FROM turns t JOIN sessions s ON t.session=s.id WHERE s.room=?1)`,
	`DELETE FROM runtime_admissions WHERE turn IN (SELECT t.id FROM turns t JOIN sessions s ON t.session=s.id WHERE s.room=?1)`,
	`DELETE FROM turn_conversations WHERE turn IN (SELECT t.id FROM turns t JOIN sessions s ON t.session=s.id WHERE s.room=?1)`,
	`DELETE FROM transcript_commentary WHERE room=?1`,
	`DELETE FROM turns WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM transcript_offsets WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM transcript_turns WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM conversation_receipts WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM runtime_checkpoints WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM agent_conversations WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM loaded_skills WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM session_handoffs WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM model_retry_inputs WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM session_conversations WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM box_workspaces WHERE box IN (SELECT b.id FROM boxes b JOIN sessions s ON s.id=b.session WHERE s.room=?1)`,
	`DELETE FROM session_accounts WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM wf_nodes WHERE run IN (SELECT id FROM wf_runs WHERE room=?1)`,
	`DELETE FROM wf_steers WHERE run IN (SELECT id FROM wf_runs WHERE room=?1)`,
	`DELETE FROM wf_node_steers WHERE run IN (SELECT id FROM wf_runs WHERE room=?1)`,
	`DELETE FROM wf_runs WHERE room=?1`,
	`DELETE FROM wf_inbox WHERE room=?1`,
	`DELETE FROM workflow_steps WHERE run IN (SELECT id FROM workflow_runs WHERE room=?1)`,
	`DELETE FROM workflow_scripts WHERE run IN (SELECT id FROM workflow_runs WHERE room=?1)`,
	`DELETE FROM workflow_runs WHERE room=?1`,
	`DELETE FROM replies_owed WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM shell_jobs WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM session_branches WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM pr_owners WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM issue_owners WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM standing_history WHERE lead IN (SELECT lead FROM task_cycles WHERE room=?1)`,
	`DELETE FROM standing_tasks WHERE lead IN (SELECT lead FROM task_cycles WHERE room=?1)`,
	`DELETE FROM task_sessions WHERE lead IN (SELECT lead FROM task_cycles WHERE room=?1)`,
	`DELETE FROM task_cycles WHERE room=?1`,
	`DELETE FROM goal_journal WHERE room=?1`,
	`DELETE FROM goal_items WHERE room=?1`,
	`DELETE FROM goals WHERE room=?1`,
	`DELETE FROM todos WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM checkins WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM boxes WHERE session IN (SELECT id FROM sessions WHERE room=?1)`,
	`DELETE FROM sessions WHERE room=?1`,
	`DELETE FROM room_pr_observed WHERE room=?1`,
	`DELETE FROM room_repos WHERE room=?1`,
	`DELETE FROM workflow_settings WHERE room=?1`,
	// A repository another room lists stays, with a default room that exists. One no room lists goes, and with it any PR or issue
	// a session of another room holds there, since no room watches that repository any more. Its CI setting goes with its row, which stops its runners as --off would.
	`UPDATE repos SET default_room=(SELECT MIN(room) FROM room_repos WHERE repo=repos.repo) WHERE default_room=?1 AND EXISTS (SELECT 1 FROM room_repos WHERE repo=repos.repo)`,
	`DELETE FROM pr_owners WHERE repo IN (SELECT repo FROM repos WHERE default_room=?1)`,
	`DELETE FROM issue_owners WHERE repo IN (SELECT repo FROM repos WHERE default_room=?1)`,
	`DELETE FROM repo_heads WHERE repo IN (SELECT repo FROM repos WHERE default_room=?1)`,
	`DELETE FROM repo_registrations WHERE repo IN (SELECT repo FROM repos WHERE default_room=?1)`,
	`DELETE FROM repos WHERE default_room=?1`,
	`DELETE FROM host_rooms WHERE room=?1`,
	`DELETE FROM room_shared WHERE room=?1`,
	`DELETE FROM account_rooms WHERE room=?1`,
	`DELETE FROM account_prefs WHERE room=?1`,
	`DELETE FROM conversation_reads WHERE room=?1`,
	`DELETE FROM room_github_accounts WHERE room=?1`,
	`DELETE FROM discord_dm_routes WHERE room=?1`,
	`DELETE FROM discord_routes WHERE room=?1`,
	`DELETE FROM discord_outbox WHERE room=?1`,
	`DELETE FROM discord_messages WHERE room=?1`,
	`DELETE FROM discord_owned WHERE room=?1`,
	`DELETE FROM rooms WHERE id=?1`,
}

// DeleteRoom removes every row of a room in one transaction. Running it again changes nothing.
func (s *Store) DeleteRoom(ctx context.Context, room contract.RoomID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var open bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE room=? AND closed_at IS NULL)", room).Scan(&open)
		if err != nil {
			return err
		}
		if open {
			return fmt.Errorf("room %s has open sessions", room)
		}
		var state string
		err = tx.QueryRowContext(ctx, "SELECT state FROM rooms WHERE id=?", room).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if state != "deleting" {
			return fmt.Errorf("room %s is not being deleted", room)
		}
		for _, statement := range deleteRoom {
			var args []any
			if strings.Contains(statement, "?1") {
				args = []any{room}
			}
			if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	})
}

// Leftover is what a deleted room still owes an offline host: a box's resources, or the room's folder when Box is empty.
type Leftover struct {
	Host  contract.HostName
	Room  contract.RoomID
	Box   contract.BoxID
	Slice string
}

// AbandonBox stops waiting for a closing box on an offline host. The box counts as deleted, so the close goes on,
// and the leftover row keeps the debt: its resources go when the host returns.
func (s *Store) AbandonBox(ctx context.Context, b box.Box, event contract.Event) error {
	_, body, err := box.Transition(b, contract.BoxDeleted, "host unreachable", event.Time)
	if err != nil {
		return err
	}
	body.Host = b.Host
	event.Body = body
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE boxes SET state=?,reason='',updated_at=? WHERE id=? AND state=?", contract.BoxDeleted, event.Time.UnixMilli(), b.ID, b.State)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO room_leftovers(host,room,box,slice) VALUES(?,?,?,?)", b.Host, b.Room, b.ID, b.Slice); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
}

// AddRoomLeftover records that a host offline at deletion still holds the room's folder.
func (s *Store) AddRoomLeftover(ctx context.Context, host contract.HostName, room contract.RoomID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO room_leftovers(host,room,box,slice) VALUES(?,?,'','')", host, room)
		return err
	})
}

// Leftovers lists the debts of the given host, boxes before folders, since a box mounts its room's folder.
func (s *Store) Leftovers(ctx context.Context, host contract.HostName) ([]Leftover, error) {
	return queryAll(ctx, s.Read(), func(rows scanner) (l Leftover, err error) {
		err = rows.Scan(&l.Host, &l.Room, &l.Box, &l.Slice)
		return
	}, "SELECT host,room,box,slice FROM room_leftovers WHERE host=? ORDER BY box='',room,box", host)
}

// LeftoverCounts tells each host's debts for host.list, so an owed cleanup stays visible.
func (s *Store) LeftoverCounts(ctx context.Context) (map[contract.HostName]int, error) {
	rows, err := s.Read().QueryContext(ctx, "SELECT host,COUNT(*) FROM room_leftovers GROUP BY host")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[contract.HostName]int)
	for rows.Next() {
		var host contract.HostName
		var count int
		if err := rows.Scan(&host, &count); err != nil {
			return nil, err
		}
		out[host] = count
	}
	return out, rows.Err()
}

// ForgetLeftover closes one debt after the host removed it.
func (s *Store) ForgetLeftover(ctx context.Context, l Leftover) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM room_leftovers WHERE host=? AND room=? AND box=?", l.Host, l.Room, l.Box)
		return err
	})
}

// AddBoxLeftover records that a host may still hold a box's resources, for the leftovers sweep to remove.
func (s *Store) AddBoxLeftover(ctx context.Context, host contract.HostName, room contract.RoomID, id contract.BoxID, slice string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if held, err := retained(ctx, tx, host, id); err != nil || held {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO room_leftovers(host,room,box,slice) VALUES(?,?,?,?)", host, room, id, slice)
		return err
	})
}
