package room

import (
	"strings"
	"testing"
	"unicode/utf16"
)

func TestSplitDiscordCodeBlocks(t *testing.T) {
	prose := strings.Repeat("A sentence outside of any code.\n", 100)
	code := strings.Repeat("  x()\n", 500)
	for _, tt := range []struct{ name, text, first, second string }{
		// How the first message ends and the second one starts, or "" for no second one.
		{"block at the start of a line", "```go\n" + code + "```\n", "x()\n\n```", "```go\n  x()"},
		{"indented block", "- A step:\n  ```go\n" + code + "  ```\n", "x()\n\n```", "```go\n  x()"},
		{"block opened after text", "Run this: ```sh\n" + code + "```\n", "x()\n\n```", "```sh\n  x()"},
		{"text after a block on one line", "```x := 1```\n" + prose, "code.\n", "A sentence"},
		{"text after a block closed at the end of a line", "```go\nx()```\n" + prose, "code.\n", "A sentence"},
		{"text after a fence that never closes", "Write ``` first.\n" + prose, "code.\n", "A sentence"},
		{"text after escaped backticks", "\\`\\`\\` and\n" + prose + "```go\nx()\n```", "code.\n", "A sentence"},
		{"text after a fence in inline code", "`` ``` `` and\n" + prose + "```go\nx()\n```", "code.\n", "A sentence"},
		{"text after a fence in single backticks", "` ``` ` and\n" + prose + "```go\nx()\n```", "code.\n", "A sentence"},
		{"blank lines after the closing fence", "```\n" + strings.Repeat("x", 1987) + "\n```\n\n", "x\n```", ""},
		{"long language", "```" + strings.Repeat("x", 33) + "\n" + code + "```", "x()\n\n```", "```\n  x()"},
		{"cut after the opening fence", strings.Repeat("x", 1985) + "\n```go\n" + code + "```", "x\n", "```go\n  x()"},
		{"long line after the opening fence", "```go\n" + strings.Repeat("x", 3000) + "\n```", "x\n```", "```go\nx"},
		{"two blocks on a long line", "```go\nx()``` and ```" + strings.Repeat("y", 3000) + "```", "x()```", " and ```y"},
		{"cut before the closing fence", "```\n" + strings.Repeat("x", 1987) + "\n```\nDone.", "x\n```", "\nDone."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chunks := SplitDiscord(tt.text)
			if tt.second == "" {
				if len(chunks) != 1 || !strings.HasSuffix(chunks[0], tt.first) {
					t.Errorf("want one message ending in %q, got %q", tt.first, chunks)
				}
			} else if len(chunks) < 2 || !strings.HasSuffix(chunks[0], tt.first) || !strings.HasPrefix(chunks[1], tt.second) {
				t.Errorf("want a first message ending in %q and a second starting with %q, got %q", tt.first, tt.second, chunks)
			}
			for _, chunk := range chunks {
				if n := len(utf16.Encode([]rune(chunk))); n > 2000 {
					t.Errorf("a message has %d UTF-16 units", n)
				}
			}
		})
	}
}
