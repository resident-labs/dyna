// Package handoff is what a fresh native conversation starts from: the engine's recovery notice and the summary of the conversation
// before it, carried once ahead of the first user text (T3 Code's ContextHandoffDelivery.ts withInlineContext). No earlier conversation
// is replayed: the new one reads what it needs with the transcript tool.
package handoff

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/resident-labs/dyna/contract"
)

// Continue is what T3 sends for a resume with no user text.
const Continue = "Continue where you left off."

// Recovery is what a fresh conversation starts from when the box opens it with no word from the engine: a harness change an engine
// that binds no conversations hands over, or an agy conversation agy can no longer resume. The box cannot tell whether the workspace
// and its jobs survived, so the notice says to check them first.
const Recovery = "Fresh model conversation. Same Dyna session. The earlier conversation is not replayed: run `dyna transcript --limit 5` to read the " +
	"latest task and results. The workspace and its jobs may not have survived the change: check them before relying on anything earlier " +
	"work left, then continue from the first unfinished step. Do not repeat completed actions."

// Prompt is T3's withInlineContext: the history ahead of the user's text. With no text the prompt is Continue.
func Prompt(context, userText string) string {
	if strings.TrimSpace(userText) == "" {
		userText = Continue
	}
	if context == "" {
		return userText
	}
	return context + "\n\nUser message:\n" + userText
}

// Carried is what a fresh conversation the engine bound starts from: the recovery notice, then the summary of the conversation before it,
// with slash commands quoted so agy runs none of them.
func Carried(binding contract.ConversationStart) string {
	return quoteSlashCommands(strings.Join(slices.DeleteFunc([]string{binding.Recovery, binding.Summary}, func(part string) bool { return part == "" }), "\n\n"))
}

// quoteSlashCommands inserts a word joiner after "/" in standalone slash-command tokens (such as "/compact" or "/goal") so
// agy does not execute quoted commands in carried text (T3 ContextHandoffDelivery.ts quoteSlashCommands). Paths with a
// second slash are left unchanged.
func quoteSlashCommands(text string) string {
	if !strings.ContainsRune(text, '/') {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	prevSpace := true
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		out.WriteString(text[i : i+size])
		if prevSpace && r == '/' {
			rest := text[i+size:]
			j := 0
			hasSlash := false
			for j < len(rest) {
				nr, ns := utf8.DecodeRuneInString(rest[j:])
				if unicode.IsSpace(nr) {
					break
				}
				if nr == '/' {
					hasSlash = true
					break
				}
				j += ns
			}
			if j > 0 && !hasSlash {
				out.WriteString("\u2060")
			}
		}
		prevSpace = unicode.IsSpace(r)
		i += size
	}
	return out.String()
}
