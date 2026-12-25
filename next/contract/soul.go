package contract

import (
	"fmt"
	"strings"
)

// SoulWords is the longest SOUL.md an agent can have, so it doesn't turn into a scratch file.
const SoulWords = 200

const MethodSessionSoul Method = "session.soul"

// SessionSoulRequest replaces a session's SOUL.md. An empty text brings the default back.
type SessionSoulRequest struct {
	Session SessionID `json:"session"`
	Soul    string    `json:"soul" desc:"Who the agent is, how it acts and what its job is, in at most 200 words. Empty brings the default back."`
}
type SessionSoulResponse struct{}

// SessionSoulChanged records a session's new SOUL.md, which its next turn reads.
type SessionSoulChanged struct {
	Session SessionID `json:"session"`
	Soul    string    `json:"soul"`
}

func (SessionSoulChanged) EventType() EventType { return "session.soul_changed" }
func (SessionSoulChanged) isEventBody()         {}

// CheckSoul says what is wrong with a new SOUL.md, or nothing.
func CheckSoul(text string) string {
	if n := len(strings.Fields(text)); n > SoulWords {
		return fmt.Sprintf("SOUL.md has at most %d words, and this has %d", SoulWords, n)
	}
	return ""
}
