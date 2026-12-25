package contract

import (
	"strings"
	"time"
)

const (
	MethodCouncilAdd    Method = "council.add"
	MethodCouncilSet    Method = "council.set"
	MethodCouncilRemove Method = "council.remove"
	MethodCouncilAsk    Method = "council.ask"
	MethodCouncilAnswer Method = "council.answer"
)

// PerspectiveWords is the longest perspective a member can have.
const PerspectiveWords = 25

// CouncilAddRequest adds a member to a room: a new session, or the open one named in Session.
type CouncilAddRequest struct {
	Room        RoomID      `json:"room"`
	Perspective string      `json:"perspective" desc:"Where this member looks first, in at most 25 words, such as: Try to break it."`
	Session     SessionID   `json:"session,omitempty" desc:"An open session of the crew, name or ID, that becomes the member and keeps its conversation. Omit it to start a new one."`
	Profile     ProfileName `json:"profile,omitempty" desc:"A new member's profile. Without it, the one the room's first member has."`
}
type CouncilAddResponse struct {
	Session SessionID `json:"session"`
	Name    string    `json:"name"`
}

type CouncilSetRequest struct {
	Session     SessionID `json:"session"`
	Perspective string    `json:"perspective"`
}
type CouncilSetResponse struct{}

type CouncilRemoveRequest struct {
	Session SessionID `json:"session"`
}

// CouncilRemoveResponse names the member that takes over the removed one's jobs.
type CouncilRemoveResponse struct {
	To string `json:"to"`
}

type VoteID string // "vote_<ulid>"

type VoteAnswer string

const (
	VoteYes VoteAnswer = "yes"
	VoteFix VoteAnswer = "fix" // yes, but fix this
	VoteNo  VoteAnswer = "no"
)

func (a VoteAnswer) Valid() bool { return a == VoteYes || a == VoteFix || a == VoteNo }

type CouncilAskRequest struct {
	Room     RoomID `json:"room"`
	Question string `json:"question"`
}
type CouncilAskResponse struct {
	Vote VoteID `json:"vote"`
}

type CouncilAnswerRequest struct {
	Vote   VoteID     `json:"vote"`
	Answer VoteAnswer `json:"answer" desc:"yes, fix (yes, but fix this) or no."`
	Reason string     `json:"reason" desc:"Your reasons. fix and no name what breaks."`
}
type CouncilAnswerResponse struct{}

// CouncilChanged records a session that joined or left the members, or a member's new perspective.
type CouncilChanged struct {
	Session     SessionID `json:"session"`
	Member      bool      `json:"member"`
	Perspective string    `json:"perspective,omitempty"`
	Parent      SessionID `json:"parent,omitempty"` // the member that took over a removed one's jobs
}

// VoteMember is one member a vote asks, with its perspective as it was then.
type VoteMember struct {
	Session     SessionID `json:"session"`
	Perspective string    `json:"perspective,omitempty"`
}

// VoteAsked is one question to every member. Nobody sees an answer before the vote closes.
type VoteAsked struct {
	Vote     VoteID       `json:"vote"`
	Question string       `json:"question"`
	Closes   time.Time    `json:"closes"`
	Members  []VoteMember `json:"members"`
}

// For narrows the question to the member that reads it.
func (v VoteAsked) For(session SessionID) VoteAsked {
	for _, m := range v.Members {
		if m.Session == session {
			v.Members = []VoteMember{m}
			break
		}
	}
	return v
}

type VoteReply struct {
	Session SessionID  `json:"session"`
	Name    string     `json:"name"`
	Answer  VoteAnswer `json:"answer,omitempty"` // empty when it did not answer in time
	Reason  string     `json:"reason,omitempty"`
}

// VoteClosed opens a vote's answers, or with Late carries one that came after that.
type VoteClosed struct {
	Vote     VoteID      `json:"vote"`
	By       Principal   `json:"by"`
	Question string      `json:"question"`
	Answers  []VoteReply `json:"answers"`
	Passed   bool        `json:"passed"`
	Late     bool        `json:"late,omitempty"`
}

func (CouncilChanged) EventType() EventType { return "council.changed" }
func (CouncilChanged) isEventBody()         {}
func (VoteAsked) EventType() EventType      { return "vote.asked" }
func (VoteAsked) isEventBody()              {}
func (VoteClosed) EventType() EventType     { return "vote.closed" }
func (VoteClosed) isEventBody()             {}

// CheckPerspective says what is wrong with a perspective, or nothing.
func CheckPerspective(text string) string {
	switch n := len(strings.Fields(text)); {
	case n == 0:
		return "a perspective is required: say in at most 25 words where this member looks first"
	case n > PerspectiveWords:
		return "a perspective has at most 25 words"
	}
	return ""
}
