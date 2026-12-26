package contract

import "strings"

// MentionName is how a session's name is written after an @, where a space would end it: Brother Opus is @Brother-Opus.
// Two open sessions of a room never share one.
func MentionName(name string) string { return strings.ReplaceAll(name, " ", "-") }
