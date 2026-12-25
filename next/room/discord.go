package room

import (
	"regexp"
	"strings"
	"unicode/utf16"
)

// discordCode finds code blocks as Discord does: any three backticks open one and the next three close it, wherever they
// stand. Without a closing fence there is no block. Escaped characters and inline code match too, so that backticks in them
// open nothing. The groups are the language and the code.
var discordCode = regexp.MustCompile("(?is)\\\\[^0-9a-z\\s]|```(?:([a-z0-9_+.#-]+)\n+)?\n*(.+?)\n*```|``.*?[^`]``(?:[^`]|$)|`.*?[^`]`(?:[^`]|$)")

// SplitDiscord respects Discord's UTF-16 limit and preserves code blocks across messages.
func SplitDiscord(text string) []string {
	const closing = 8 // kept free for a closing fence
	text = string([]rune(text))
	units := func(s string) int { return len(utf16.Encode([]rune(s))) }
	blocks := discordCode.FindAllStringSubmatchIndex(text, -1)
	var chunks []string
	prefix := ""
	for at := 0; at < len(text); {
		capacity := 2000 - units(prefix) - closing
		end, lastLine := len(text), at
		for i, r := range text[at:] {
			if capacity -= utf16.RuneLen(r); capacity < 0 {
				end = at + i
				break
			}
			if r == '\n' {
				lastLine = at + i + 1
			}
		}
		limit := end
		if end < len(text) && lastLine > at {
			end = lastLine
		}
		// The first block that ends after the cut is the only one it can fall into.
		for len(blocks) > 0 && (blocks[0][1] <= end || blocks[0][4] < 0) {
			blocks = blocks[1:]
		}
		chunk, next := prefix, ""
		if len(blocks) > 0 && blocks[0][0] < end {
			block := blocks[0]
			start, stop, code := block[0], block[1], block[4]
			// A cut right after the opening fence would leave an empty block.
			if end <= code {
				if strings.TrimSpace(text[at:max(at, start)]) != "" {
					end = start
				} else {
					end = min(limit, stop)
				}
			}
			if end >= len(strings.TrimRight(text[:block[5]], " \t\n")) && units(text[end:stop]) <= closing {
				// Only the closing fence is left, and it fits into the space kept for one.
				end = stop
			} else if end > start {
				language := ""
				if block[2] >= 0 && block[3]-block[2] <= 32 {
					language = text[block[2]:block[3]]
				}
				next = "```" + language + "\n"
			}
		}
		chunk += text[at:end]
		if next != "" {
			chunk += "\n```"
		}
		// Discord refuses a blank message.
		if len(chunks) == 0 || strings.TrimSpace(chunk) != "" {
			chunks = append(chunks, chunk)
		}
		at, prefix = end, next
	}
	return chunks
}
