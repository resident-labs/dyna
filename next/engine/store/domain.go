package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// AllRootApprovals is a slice of strings, which JSON marshaling cannot fail to encode.
var defaultRootApprovals, _ = json.Marshal(contract.AllRootApprovals)

// defaultGitHubWrites is a new room's githubWrites setting as stored. A room made before it was the default keeps what it stored.
var defaultGitHubWrites, _ = json.Marshal(contract.DefaultGitHubWrites)

var ErrParentClosing = errors.New("parent session is closing")

// ErrNameTaken is a session start whose name an open session in the room already has.
var ErrNameTaken = errors.New("session name taken")
var ErrSessionClosing = errors.New("session is closing")
var ErrTurnRunning = errors.New("session has a running turn")
var ErrVisualForbidden = errors.New("visual belongs to another room or author")
var ErrVisualNoAuthor = errors.New("visual has no session author")

type VisualSupersededError struct {
	Event   contract.EventID
	Version int
	Seq     int64
}

func (e *VisualSupersededError) Error() string { return "visual has a newer version" }

var ErrParentHostAbsent = errors.New("sameHost requires a parent with an assigned host")

// Session describes the stored session and its box.
type Session struct {
	ID          contract.SessionID
	Turn        contract.TurnID // read back only: active turn captured with session identity
	Room        contract.RoomID
	Name        string
	Repo        contract.RepoName
	Profile     contract.ProfileName
	Box         contract.BoxID
	CloseReason contract.SessionCloseReason
	NewRoomName string          // nonempty only for a new room root
	Compose     string          // the compose file this session chose when it started, or ""
	GPU         contract.GPUGiB // the VRAM its box asks of a card (5.5); set to start, not read back
	Agy         bool            // its box waits for a host that has agy; set to start, not read back
	Root        bool            // read back only: the session has no parent
	Closing     bool            // read back only: the session is closing
	ClearedAt   int64           // read back only: unix millis when a clear is pending for the next turn, or 0
	Handoff     bool            // read back only: its next conversation starts from a handoff of the earlier files
	HandoffGen  int64           // read back only: names that handoff, the events seq it became due at; 0 when none

	Standing     bool          // read back only: uses a new listener at each cycle boundary
	TaskDuration time.Duration // only at creation of a dedicated task lead
	TaskEvery    time.Duration // nonzero only for a standing lead
}

// RoomExists returns sql.ErrNoRows when the room does not exist.
func (s *Store) RoomExists(ctx context.Context, room contract.RoomID) error {
	var id contract.RoomID
	return s.Read().QueryRowContext(ctx, "SELECT id FROM rooms WHERE id=?", room).Scan(&id)
}

func (s *Store) CreateRoom(ctx context.Context, id contract.RoomID, name string, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,root_approves,github_writes) VALUES(?,?,?,?,?,?,?)", id, name, at.UnixMilli(), 0, 0, string(defaultRootApprovals), string(defaultGitHubWrites))
		return err
	})
}
