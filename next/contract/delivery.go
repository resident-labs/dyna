package contract

type Surface string

const (
	SurfaceDiscord Surface = "discord"
	SurfaceFeed    Surface = "feed"    // a post in the room feed, by anyone
	SurfaceDM      Surface = "dm"      // the owner, in this session's DM
	SurfaceSession Surface = "session" // the engine, from another session's turn: a brief or a result
	SurfaceService Surface = "service" // a helper service (M3)
	SurfaceEngine  Surface = "engine"  // a system event
)

type ConversationKind string // "feed" | "dm"

type Conversation struct {
	Kind    ConversationKind `json:"kind"`
	Channel string           `json:"channel,omitempty"` // Discord only
	Session SessionID        `json:"session,omitempty"` // dm only
}

type ReplyKind string

const (
	ReplyFinal ReplyKind = "final" // the engine delivers the final response to Target
	ReplyPost  ReplyKind = "post"  // no reply is delivered
	ReplyNone  ReplyKind = "none"  // nothing is owed, so it must not stop work in progress
)

type ReplyChannel struct {
	Kind    ReplyKind    `json:"kind"`
	Target  Principal    `json:"target,omitempty"`
	Home    Conversation `json:"home,omitempty"`
	ReplyTo EventID      `json:"replyTo,omitempty"`
}

type Delivery struct {
	Seq      int64        `json:"seq"` // the event
	To       Principal    `json:"to"`  // a session
	Surface  Surface      `json:"surface"`
	Reply    ReplyChannel `json:"reply"`
	Wake     bool         `json:"wake"`               // starts or steers a turn
	MeantFor SessionID    `json:"meantFor,omitempty"` // the parent it was sent to, which could not receive, so it went up
	Why      string       `json:"why,omitempty"`      // what stopped MeantFor, such as "box failed"
	Named    bool         `json:"-"`                  // a turn's final message names To
}

const (
	ConversationDiscord ConversationKind = "discord"
	ConversationFeed    ConversationKind = "feed"
	ConversationDM      ConversationKind = "dm"
)
