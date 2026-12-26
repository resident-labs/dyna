package room

import (
	"regexp"
	"slices"
	"strings"
)

var mentionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*`)

// MentionNames returns the names text writes as @name, each once, by the app's rule (web/src/lib/mentions.ts): an @ opens
// a name at the start of the text or after a space or "(". Names inside backticks, on a quoted line (>), after a backslash
// or in a package name such as @scope/pkg don't count. A name keeps the punctuation after it, which may be part of it.
func MentionNames(text string) []string {
	var names []string
	code := 0
	quoted := false
	for i := 0; i < len(text); i++ {
		if i == 0 || text[i-1] == '\n' {
			quoted = strings.HasPrefix(strings.TrimLeft(text[i:], " \t"), ">")
		}
		switch text[i] {
		case '`':
			// A code span closes only with the backtick run that opened it.
			n := len(text[i:]) - len(strings.TrimLeft(text[i:], "`"))
			switch code {
			case 0:
				code = n
			case n:
				code = 0
			}
			i += n - 1
		case '@':
			if code != 0 || quoted || i > 0 && !strings.ContainsRune(" \t\r\n(", rune(text[i-1])) {
				continue
			}
			name := mentionName.FindString(text[i+1:])
			after := text[i+1+len(name):]
			// These go on with a path, an address or a longer word, so the name isn't whole.
			if name == "" || after != "" && strings.ContainsRune(`/\@+~=#%$`, rune(after[0])) || slices.Contains(names, name) {
				continue
			}
			names = append(names, name)
		}
	}
	return names
}
