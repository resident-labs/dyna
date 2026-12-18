package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"
)

const (
	MethodHostexecList Method    = "hostexec.list"
	MethodHostexecRun  Method    = "hostexec.run"
	MethodHostexecStop Method    = "hostexec.stop"
	ErrNoGrant         ErrorCode = "no_grant"
	ErrCommandTooLong  ErrorCode = "command_too_long"
)

const HostJobDescriptionLimit = 1024 // bytes after masking

// HostexecRunRequest runs Command on Host with bash -c.
type HostexecRunRequest struct {
	Job         ShellJobID `json:"job,omitempty"`
	Description string     `json:"description,omitempty"`
	Host        HostName   `json:"host"`
	Command     string     `json:"command"`
	Cwd         string     `json:"cwd"`
	Timeout     DurationMS `json:"timeout"`
	ClientID    string     `json:"clientId,omitempty"` // at most 64 characters; names the run for HostexecStopRequest
}
type HostexecRunResponse struct {
	Operation Operation `json:"operation"`
	Notified  bool      `json:"notified,omitempty"` // the engine already delivered op.ran to the session
}

// HostexecStopRequest stops the caller's own run that its HostexecRunRequest named ClientID. A call that only went away
// stops nothing, since the box's connection to the engine can drop while the run is fine.
type HostexecStopRequest struct {
	ClientID string `json:"clientId"`
}
type HostexecStopResponse struct{}
type HostexecListRequest struct{}
type HostexecListResponse struct {
	Grants []Grant `json:"grants"`
}

type HostexecRunArgs struct {
	Job         ShellJobID `json:"job,omitempty"`
	Description string     `json:"description,omitempty"`
	Room        RoomID     `json:"room"`
	Host        HostName   `json:"host"`
	Argv        []string   `json:"argv"`
	Cwd         string     `json:"cwd"`
	Timeout     DurationMS `json:"timeout"`
	Grant       GrantID    `json:"grant"`
	// Collect is set by the engine as it runs, never stored or sent: it is the run that reads back and removes a run's $DYNA_OUT.
	Collect bool `json:"-"`
	// Attach is set by the engine as it resumes a run after a restart, never stored or sent: it follows the files of the run the
	// host already holds instead of starting the command.
	Attach bool `json:"-"`
}

func (HostexecRunArgs) OpKind() OpKind          { return "hostexec.run" }
func (HostexecRunArgs) isOpArgs()               {}
func (a HostexecRunArgs) OperationRoom() RoomID { return a.Room }

func (a *HostexecRunArgs) UnmarshalJSON(data []byte) error {
	type plain HostexecRunArgs
	var v plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	if v.Room == "" || v.Host == "" || len(v.Argv) == 0 || v.Argv[0] == "" || v.Timeout <= 0 || v.Timeout > DurationMS((2*time.Hour).Milliseconds()) || v.Grant == "" {
		return errors.New("invalid hostexec run")
	}
	*a = HostexecRunArgs(v)
	return nil
}
