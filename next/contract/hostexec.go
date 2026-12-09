package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

type HostexecGrantArgs struct {
	Room   RoomID     `json:"room"`
	To     Principal  `json:"to"`
	Hosts  []HostName `json:"hosts"`
	Reason string     `json:"reason"`
}

func (HostexecGrantArgs) OpKind() OpKind          { return "hostexec.grant" }
func (HostexecGrantArgs) isOpArgs()               {}
func (a HostexecGrantArgs) OperationRoom() RoomID { return a.Room }

type GrantExpired struct {
	Grant GrantID `json:"grant"`
}

func (GrantExpired) EventType() EventType { return "grant.expired" }
func (GrantExpired) isEventBody()         {}

// UnmarshalJSON validates external grant requests. A box may leave room and to empty; the engine fills them from the box connection.
func (a *HostexecGrantArgs) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid hostexec grant")
	}
	var v struct {
		Room   RoomID          `json:"room"`
		To     json.RawMessage `json:"to"`
		Hosts  []HostName      `json:"hosts"`
		Reason string          `json:"reason"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	var to Principal
	if raw := bytes.TrimSpace(v.To); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if raw[0] == '"' {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			if s != "" {
				to = Principal{Kind: PrincipalSession, Session: SessionID(s)}
			}
		} else {
			pdec := json.NewDecoder(bytes.NewReader(raw))
			pdec.DisallowUnknownFields()
			if err := pdec.Decode(&to); err != nil {
				return errors.New("to must be a session name, ID, or session principal")
			}
		}
	}
	if to.Kind != PrincipalSession && to.Kind != "" {
		return errors.New("to must be a session name, ID, or session principal")
	}
	if len(v.Hosts) == 0 {
		return errors.New("hosts is required (a list of host names)")
	}
	if v.Reason == "" {
		return errors.New("reason is required (one line, at most 300 characters)")
	}
	if !utf8.ValidString(v.Reason) || utf8.RuneCountInString(v.Reason) > 300 || strings.ContainsAny(v.Reason, "\r\n") {
		return errors.New("reason must be one line of at most 300 characters")
	}
	*a = HostexecGrantArgs{Room: v.Room, To: to, Hosts: v.Hosts, Reason: v.Reason}
	return nil
}
