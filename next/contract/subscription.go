package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

const (
	MethodSubscriptionFire       Method = "subscription.fire"
	MethodSubscriptionUpdate     Method = "subscription.update"
	MethodSubscriptionState      Method = "subscription.state"
	MethodSubscriptionAdd        Method = "subscription.add"
	MethodSubscriptionList       Method = "subscription.list"
	MethodSubscriptionRemove     Method = "subscription.remove"
	MethodSubscriptionSetEnabled Method = "subscription.set_enabled"
)

type SubscriptionScope string

const (
	ScopeMachine SubscriptionScope = "machine"
	ScopeRoom    SubscriptionScope = "room"
	ScopeSession SubscriptionScope = "session"
)

// Subscription is a hook as a typed event subscription (spec 8.5). Exactly
// one of On and Every, and exactly one of Wake, Run and Inbox, is set (Workflow and Parent, from workflows v1, are refused). Wake is the ID of the session it wakes.
type Subscription struct {
	ID         SubscriptionID        `json:"id"`
	Scope      SubscriptionScope     `json:"scope"`
	Room       RoomID                `json:"room,omitempty"`
	Session    SessionID             `json:"session,omitempty"`
	On         []EventType           `json:"on,omitempty"`
	Where      []string              `json:"where,omitempty" desc:"Filters on repo, author, actor, label, kind, number or service: key=value, key!=value or text~value; all must hold; kind=a,b matches any."`
	Every      Duration              `json:"every,omitempty"`
	Wake       SessionID             `json:"wake,omitempty"`
	Run        *RunSpec              `json:"run,omitempty"`
	Workflow   *WorkflowSubscription `json:"workflow,omitempty" desc:"{script, args}: starts a service, one run that handles each matching event through serve(handler) in its script. Root or owner, room scope."`
	Inbox      string                `json:"inbox,omitempty" desc:"The name of a workflows v2 inbox in the room: each matching event, or each tick of every alone, becomes an item there. Root or owner, room scope."`
	Key        string                `json:"key,omitempty" desc:"A key's events are handled one at a time, keys at once: a literal, or a template with {repo} and {number}, such as {repo}#{number}."`
	Latest     bool                  `json:"latest,omitempty" desc:"Keep only the newest waiting event per key; an event in a handler is never replaced."`
	Parent     SessionID             `json:"parent,omitempty" desc:"The session the service reports to and that may steer it; root by default, or when it has closed."`
	IncludeOwn bool                  `json:"includeOwn,omitempty" desc:"Own account is the GitHub account Dyna acts as in this room. Allow its comments, reviews and metadata to start workflows; own pushes, merges and CI always may."`
}

type WorkflowSubscription struct {
	Script string                     `json:"script"`
	Args   map[string]json.RawMessage `json:"args,omitempty"`
}

type RunSpec struct {
	Command []string    `json:"command"`
	Image   string      `json:"image"`
	Size    BoxSizeName `json:"size"`
	Host    HostName    `json:"host,omitempty"` // Every Run goes to this host and waits for it. File locks need this, as they stop at a host.
	Files   []RunFile   `json:"files,omitempty"`
}

type RunFile struct {
	Path string `json:"path"` // inside the box
	Body string `json:"body"`
}

// SubscriptionAddRequest creates one subscription (spec 8.5). The engine picks its ID. Exactly one of
// On and Every, and exactly one of Wake, Run, Workflow and Inbox, is set. Scope room names Room, scope session names
// Session, and scope machine names neither room nor session. Session and Wake each take a session's name in Room, or in the
// caller's room with no Room, or its ID. Where filters On, as key=value, key!=value and text~value, all of which must hold.
type SubscriptionAddRequest struct {
	Scope      SubscriptionScope     `json:"scope" desc:"What the subscription belongs to: session, room or machine. A session's subscription ends when the session closes. Room scope is root's, and machine scope is the owner's."`
	Room       RoomID                `json:"room,omitempty" desc:"A room_… ID, from your instructions. Omitted, it is your own room."`
	Session    string                `json:"session,omitempty" desc:"With scope session, the session it belongs to: a name in the room, such as upstream-sync, or a ses_… ID."`
	On         []EventType           `json:"on,omitempty" desc:"Event types that fire it, such as github.pr.opened; dyna subscription events lists them. Give on, every, or both for a digest: with both, the matching events gather and each every that has any wakes once with all of them."`
	Where      []string              `json:"where,omitempty" desc:"Filters on repo, author, actor, label, kind, number or service: key=value, key!=value or text~value; all must hold; kind=a,b matches any."`
	Every      Duration              `json:"every,omitempty" desc:"A schedule, as a duration string such as 1h, 15m or 90s, of at least 1m. Give on, every, or both for a digest, which needs wake."`
	Wake       string                `json:"wake,omitempty" desc:"The session to wake: a name in the room, such as upstream-sync, or a ses_… ID. Give wake, run or inbox."`
	Run        *RunSpec              `json:"run,omitempty" desc:"A command for a small box: command, image (base, or an image folder of the room's default repository), size (small or agent), and optional host and files. Owner or root only. Give wake, run or inbox."`
	Workflow   *WorkflowSubscription `json:"workflow,omitempty" desc:"Refused: workflows v1's services are gone; use inbox."`
	Inbox      string                `json:"inbox,omitempty" desc:"A workflow inbox in the room, the meta.name of a persistent run: each matching event, or each tick of every alone, becomes an item there, and waits while no run holds the name. Root or owner, room scope."`
	Key        string                `json:"key,omitempty" desc:"An inbox item's key: a literal, or a template with {repo} and {number}, such as {repo}#{number}."`
	Latest     bool                  `json:"latest,omitempty" desc:"With key: a new item replaces a waiting item of the same key, never one being handled."`
	Parent     SessionID             `json:"parent,omitempty" desc:"Refused: workflows v1's services are gone; an inbox's run reports to the session that started it."`
	IncludeOwn bool                  `json:"includeOwn,omitempty" desc:"Own account is the GitHub account Dyna acts as in this room. Allow its comments, reviews and metadata, and PRs the room's own sessions open, to become inbox items; own pushes, merges and CI always may."`
}

// UnmarshalJSON refuses a number for every and an object for session or wake, naming the field and the form it takes.
func (r *SubscriptionAddRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["every"]; ok && !jsonString(raw) {
		return fmt.Errorf(`every is a duration string such as "1h", "15m" or "90s", not %s`, rawKind(raw))
	}
	for _, name := range []string{"session", "wake"} {
		if raw, ok := fields[name]; ok && !jsonString(raw) {
			return fmt.Errorf(`%s is a session name or ID as a string, such as "upstream-sync" or "ses_…", not %s`, name, rawKind(raw))
		}
	}
	type plain SubscriptionAddRequest
	var v plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*r = SubscriptionAddRequest(v)
	return nil
}

// jsonString says whether raw is a string or null, which is the field left out.
func jsonString(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '"' || string(raw) == "null"
}

// rawKind names a JSON value that is not a string: a number or a boolean as written, or an object or an array.
func rawKind(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) > 0 && raw[0] == '{':
		return "an object"
	case len(raw) > 0 && raw[0] == '[':
		return "an array"
	case string(raw) == "true", string(raw) == "false":
		return string(raw)
	}
	return "the number " + string(raw)
}

type SubscriptionAddResponse struct {
	ID SubscriptionID `json:"id"`
}

// SubscriptionListRequest lists a room's subscriptions, its sessions' included. With no room the owner
// gets the machine's.
type SubscriptionListRequest struct {
	Room RoomID `json:"room,omitempty" desc:"A room_… ID, from your instructions. Omitted, it is your own room."`
}
type SubscriptionListResponse struct {
	Subscriptions []SubscriptionInfo `json:"subscriptions"`
}

// SubscriptionInfo is one subscription and what it is doing.
type SubscriptionInfo struct {
	Waiting      int          `json:"waiting"`
	Subscription Subscription `json:"subscription"`
	Disabled     bool         `json:"disabled,omitempty"`
	Default      bool         `json:"default,omitempty"` // the room's own subscription for root
	Running      bool         `json:"running,omitempty"`
	Failures     int          `json:"failures,omitempty"` // Run failures in a row
	NextAt       *time.Time   `json:"nextAt,omitempty"`   // the next firing, counting any backoff
	LastAt       *time.Time   `json:"lastAt,omitempty"`
	Last         HookResult   `json:"last,omitempty"`
}

type SubscriptionFireRequest struct {
	ID    SubscriptionID  `json:"id"`
	Key   *string         `json:"key,omitempty" desc:"Use this key as written instead of the one the event resolves to."`
	Event json.RawMessage `json:"event,omitempty" desc:"An event envelope with top-level type and body, at most 1 MiB; mutually exclusive with data. Omit both to queue hook.due. Filters do not apply to a manual fire."`
	Data  json.RawMessage `json:"data,omitempty" desc:"Any JSON, at most 1 MiB, delivered as event.body.data in hook.fired. Mutually exclusive with event. The key template resolves with empty repo and number 0 unless key is supplied."`
}
type SubscriptionFireResponse struct{}

type SubscriptionUpdateRequest struct {
	ID       SubscriptionID        `json:"id"`
	On       *[]EventType          `json:"on,omitempty" desc:"Event types that fire it, such as github.pr.opened; dyna subscription events lists them. Give on, every, or both for a digest: with both, the matching events gather and each every that has any wakes once with all of them."`
	Every    *string               `json:"every,omitempty" desc:"A schedule, as a duration string such as 1h, 15m or 90s, of at least 1m. Give on, every, or both for a digest, which needs wake."`
	Workflow *WorkflowSubscription `json:"workflow,omitempty" desc:"Replaces script and args together; omitted args become none."`
	Where    *[]string             `json:"where,omitempty" desc:"Filters on repo, author, actor, label, kind, number or service: key=value, key!=value or text~value; all must hold; kind=a,b matches any."`
	Key      *string               `json:"key,omitempty" desc:"A key's events are handled one at a time, keys at once: a literal, or a template with {repo} and {number}, such as {repo}#{number}."`
	Latest   *bool                 `json:"latest,omitempty" desc:"Keep only the newest waiting event per key; an event in a handler is never replaced."`
	Parent   *SessionID            `json:"parent,omitempty" desc:"The session the service reports to and that may steer it; root by default, or when it has closed."`
}

// UnmarshalJSON refuses a number for every, naming the field and the form it takes.
func (r *SubscriptionUpdateRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["every"]; ok && !jsonString(raw) {
		return fmt.Errorf(`every is a duration string such as "1h", "15m" or "90s", not %s`, rawKind(raw))
	}
	type plain SubscriptionUpdateRequest
	var v plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*r = SubscriptionUpdateRequest(v)
	return nil
}

type SubscriptionUpdateResponse struct{}

type SubscriptionStateRequest struct {
	ID    SubscriptionID  `json:"id"`
	Key   *string         `json:"key,omitempty" desc:"Read or reset this literal key; omitted lists all stored keys."`
	Value json.RawMessage `json:"value,omitempty" desc:"Write JSON for the key, up to 64 KiB; null resets it. Omit to read."`
}
type SubscriptionKeyState struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}
type SubscriptionStateResponse struct {
	States []SubscriptionKeyState `json:"states"`
}

type SubscriptionRemoveRequest struct {
	ID SubscriptionID `json:"id"`
}
type SubscriptionRemoveResponse struct{}

type SubscriptionSetEnabledRequest struct {
	ID      SubscriptionID `json:"id"`
	Enabled bool           `json:"enabled"`
}
type SubscriptionSetEnabledResponse struct{}

type HookResult string

const (
	HookPassed  HookResult = "passed"
	HookFailed  HookResult = "failed"
	HookStopped HookResult = "stopped" // its subscription or room went while it ran
)

// HookFinished ends one Run (spec 8.5) and wakes nobody. Output is the end of what the command wrote, and
// it reaches a session as outside text (decision 13).
type HookFinished struct {
	Subscription SubscriptionID `json:"subscription"`
	Result       HookResult     `json:"result"`
	ExitCode     int            `json:"exitCode"`
	Cause        FailureCause   `json:"cause,omitempty"` // why a failed Run has no exit code of its own
	Output       string         `json:"output,omitempty"`
	Failures     int            `json:"failures,omitempty"` // failures in a row, counting this one
	RetryAt      *time.Time     `json:"retryAt,omitempty"`  // the end of the backoff
}

// HookDue is what a scheduled Wake delivers, since a schedule has no event of its own.
type HookDue struct {
	Subscription SubscriptionID `json:"subscription"`
}

// HookFired carries custom JSON supplied by a manual subscription fire.
type HookFired struct {
	Subscription SubscriptionID  `json:"subscription"`
	Data         json.RawMessage `json:"data"`
}

// HookDigest is what a digest's Wake delivers: the events its on matched since the last one, each rendered as a wake would be.
type HookDigest struct {
	Subscription SubscriptionID `json:"subscription"`
	Events       []string       `json:"events"`
	More         int            `json:"more,omitempty"` // events gathered past the ones listed
}

// NoticePosted is an engine notice to a room, which the default subscription wakes root on.
type NoticePosted struct {
	Text string `json:"text"`
}

func (HookFinished) EventType() EventType { return "hook.finished" }
func (HookFinished) isEventBody()         {}
func (HookDue) EventType() EventType      { return "hook.due" }
func (HookDue) isEventBody()              {}
func (HookFired) EventType() EventType    { return "hook.fired" }
func (HookFired) isEventBody()            {}
func (HookDigest) EventType() EventType   { return "hook.digest" }
func (HookDigest) isEventBody()           {}
func (NoticePosted) EventType() EventType { return "notice.posted" }
func (NoticePosted) isEventBody()         {}
