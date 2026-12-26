package compute

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/contract"
)

// A failed file call says what it needed to know: a failed edit shows the text that is there, and a missing file what exists
// near it. An agent then corrects the call without another read or search.

const (
	hintFileBytes = 2 << 20 // larger files get no hint
	hintLines     = 14      // lines of the file that a failed edit shows
	hintLineChars = 240     // characters of each
	hintPlaces    = 6       // places or paths that a hint lists
	hintFolders   = 100     // folders at one level that the search for a moved path tries
	nearbyDepth   = 4       // levels that the search for a file of the same name goes down
	nearbyEntries = 4000    // entries it looks at
	nearbyTime    = 150 * time.Millisecond
)

// hint adds to the text of a failed call of a file tool. The tool's own words stay first.
func hint(tool extension.ToolDefinition, dir string, args json.RawMessage, result contract.ToolResult) contract.ToolResult {
	if !result.IsError || len(result.Content) != 1 || result.Content[0].Type != "text" {
		return result
	}
	said := &result.Content[0].Text
	if tool.PrepareArguments != nil {
		prepared, err := tool.PrepareArguments(args)
		if err != nil {
			return result
		}
		args = prepared
	}
	var input struct {
		Path  string
		Edits []struct{ OldText string }
	}
	if json.Unmarshal(args, &input) != nil || input.Path == "" {
		return result
	}
	path, err := normalizePiGPath(input.Path, dir)
	if err != nil {
		return result
	}
	var more string
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		more = missingHint(path)
	} else if piece, found, ok := failedPiece(*said); ok && tool.Name == "edit" && piece < len(input.Edits) {
		if text, ok := hintFile(path); ok {
			old := strings.ReplaceAll(input.Edits[piece].OldText, "\r\n", "\n")
			if found {
				more = repeatedHint(text, old)
			} else {
				more = closestHint(text, old)
			}
		}
		if len(input.Edits) > 1 {
			more = strings.TrimPrefix(more+"\nNone of the "+strconv.Itoa(len(input.Edits))+" edits were applied.", "\n")
		}
	}
	if more != "" {
		*said += "\n" + more
	}
	return result
}

var pieceNumber = regexp.MustCompile(`^(?:Could not find|Found \d+ occurrences of) edits\[(\d+)\]`)

// failedPiece reads which piece of an edit failed, and whether it was found several times rather than not at all.
func failedPiece(text string) (piece int, found, ok bool) {
	found = strings.HasPrefix(text, "Found ")
	if match := pieceNumber.FindStringSubmatch(text); match != nil {
		piece, _ = strconv.Atoi(match[1])
		return piece, found, true
	}
	return 0, found, strings.HasPrefix(text, "Could not find the exact text") || found && strings.Contains(text, "occurrences of the text")
}

func hintFile(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > hintFileBytes {
		return "", false
	}
	data, err := os.ReadFile(path)
	return strings.ReplaceAll(string(data), "\r\n", "\n"), err == nil
}

// repeatedHint lists where the text stands, each place with the line before it, which tells the places apart.
func repeatedHint(text, old string) string {
	var places []string
	total := 0
	for from := 0; old != ""; total++ {
		i := strings.Index(text[from:], old)
		if i < 0 {
			break
		}
		at := from + i
		from = at + len(old)
		if total >= hintPlaces {
			continue
		}
		line := strings.Count(text[:at], "\n")
		place := "line " + strconv.Itoa(line+1)
		if line > 0 {
			before := strings.Split(text[:at], "\n")[line-1]
			place += ", after: " + short(before)
		}
		places = append(places, place)
	}
	if total < 2 {
		return ""
	}
	if total > hintPlaces {
		places = append(places, fmt.Sprintf("and %d more", total-hintPlaces))
	}
	return "It starts at:\n" + strings.Join(places, "\n")
}

// closestHint shows the place in the file that is most like the text, from just before the first line that differs.
func closestHint(text, old string) string {
	file, want := strings.Split(text, "\n"), strings.Split(strings.Trim(old, "\n"), "\n")
	start, ok := closest(file, want)
	if !ok {
		return fmt.Sprintf("Nothing in the file is like it. The file has %d lines.", len(file))
	}
	differs := -1
	for i, line := range want {
		if at := start + i; at < 0 || at >= len(file) || !sameLine(file[at], line, i == 0, i == len(want)-1) {
			differs = i
			break
		}
	}
	if differs < 0 {
		return ""
	}
	var b strings.Builder
	at := start + differs
	switch {
	case at < 0 || at >= len(file):
		fmt.Fprintf(&b, "The closest place is line %d, and the file ends before this line of oldText:\n%s\n", max(start, 0)+1, short(want[differs]))
	case strings.Join(strings.Fields(file[at]), " ") == strings.Join(strings.Fields(want[differs]), " "):
		fmt.Fprintf(&b, "The closest place is line %d. Line %d differs only in its spaces: the file has %q, oldText has %q.\n", max(start, 0)+1, at+1, short(file[at]), short(want[differs]))
	default:
		fmt.Fprintf(&b, "The closest place is line %d. Line %d is the first that differs. oldText has:\n%s\n", max(start, 0)+1, at+1, short(want[differs]))
	}
	first := max(0, min(at, len(file)-1)-3)
	last := min(len(file), first+hintLines, max(start+len(want)+1, at+3))
	fmt.Fprintf(&b, "The file's lines %d to %d:\n", first+1, last)
	for _, line := range file[first:last] {
		b.WriteString(short(line) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// sameLine says whether the edit takes the two lines as equal: it ignores spaces at a line's end, and its text may begin in
// the middle of its first line and stop in the middle of its last.
func sameLine(file, want string, first, last bool) bool {
	file = strings.TrimRight(file, " \t")
	switch trimmed := strings.TrimRight(want, " \t"); {
	case first && last:
		return strings.Contains(file, trimmed)
	case first:
		return strings.HasSuffix(file, trimmed)
	case last:
		return strings.HasPrefix(file, trimmed)
	default:
		return file == trimmed
	}
}

// closest finds where in the file the wanted lines would start. Each wanted line votes for the starts at which the file has the
// same line, and a rare line's vote weighs more. With no such line, the longest wanted line picks the line that shares most of
// its words.
func closest(file, want []string) (int, bool) {
	at := map[string][]int{}
	for i, line := range file {
		if line = strings.Join(strings.Fields(line), " "); len(line) > 2 {
			at[line] = append(at[line], i)
		}
	}
	votes := map[int]float64{}
	for i, line := range want {
		places := at[strings.Join(strings.Fields(line), " ")]
		for _, place := range places[:min(len(places), 200)] {
			votes[place-i] += float64(min(len(line), 80)) / float64(len(places))
		}
	}
	best, most := 0, 0.0
	for start, weight := range votes {
		if weight > most || weight == most && start < best {
			best, most = start, weight
		}
	}
	if most > 0 {
		return best, true
	}
	longest := 0
	for i, line := range want {
		if len(strings.TrimSpace(line)) > len(strings.TrimSpace(want[longest])) {
			longest = i
		}
	}
	wanted := words(want[longest])
	for i, line := range file {
		has := words(line)
		shared := 0
		for word := range wanted {
			if has[word] {
				shared++
			}
		}
		if like := float64(shared) / float64(max(len(wanted), len(has), 1)); like > most {
			best, most = i-longest, like
		}
	}
	return best, most >= 0.5
}

var wordBreak = regexp.MustCompile(`[^\pL\pN_]+`)

func words(line string) map[string]bool {
	set := map[string]bool{}
	for _, word := range wordBreak.Split(line, -1) {
		if word != "" {
			set[word] = true
		}
	}
	return set
}

func short(line string) string {
	if runes := []rune(line); len(runes) > hintLineChars {
		return string(runes[:hintLineChars]) + "… (cut)"
	}
	return line
}

// missingHint names the nearest folder that exists, what in it is like the missing name, and files of the same name near it.
func missingHint(path string) string {
	folder, rest := filepath.Dir(path), filepath.Base(path)
	for {
		if info, err := os.Stat(folder); err == nil {
			if !info.IsDir() {
				return folder + " is a file, not a folder."
			}
			break
		}
		parent := filepath.Dir(folder)
		if parent == folder {
			return ""
		}
		rest = filepath.Join(filepath.Base(folder), rest)
		folder = parent
	}
	next, _, deeper := strings.Cut(rest, string(filepath.Separator))
	var b strings.Builder
	if deeper {
		fmt.Fprintf(&b, "The nearest folder that exists is %s.", folder)
	}
	entries, _ := os.ReadDir(folder)
	var names, alike []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		names = append(names, name)
		if stem(name) == stem(next) || len(stem(next)) > 3 && len(stem(name)) > 3 && (strings.Contains(stem(name), stem(next)) || strings.Contains(stem(next), stem(name))) {
			alike = append(alike, name)
		}
	}
	switch {
	case len(names) == 0:
		b.WriteString(" The folder is empty.")
	case len(names) <= hintPlaces*2:
		b.WriteString(" The folder has: " + strings.Join(names, ", ") + ".")
	case len(alike) > 0:
		b.WriteString(" The folder has, among others: " + strings.Join(alike[:min(len(alike), hintPlaces)], ", ") + ".")
	}
	same := moved(folder, entries, rest)
	if len(same) == 0 {
		same = nearby(folder, rest)
	}
	if len(same) > 0 {
		b.WriteString(" The same name exists at: " + strings.Join(same, ", ") + ".")
	}
	return strings.TrimSpace(b.String())
}

// stem is a file's name without its extension and case.
func stem(name string) string {
	name = strings.ToLower(strings.TrimSuffix(name, "/"))
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}

// moved finds the whole missing part one or two folders further down, as when a path left out the repository's folder.
func moved(folder string, entries []fs.DirEntry, rest string) []string {
	if len(entries) > hintFolders {
		return nil
	}
	var found []string
	try := func(folder string) {
		if path := filepath.Join(folder, rest); len(found) < 3 {
			if _, err := os.Stat(path); err == nil {
				found = append(found, path)
			}
		}
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		below := filepath.Join(folder, entry.Name())
		try(below)
		if deeper, _ := os.ReadDir(below); len(deeper) <= hintFolders {
			for _, entry := range deeper {
				if entry.IsDir() {
					try(filepath.Join(below, entry.Name()))
				}
			}
		}
	}
	return found
}

// nearby finds what has the missing file's name around the folder, up to two folders above it, and puts the paths that end most
// like the missing one first. It looks at a bounded number of entries for a bounded time.
func nearby(folder, rest string) []string {
	name, started, seen := filepath.Base(rest), time.Now(), 0
	for range 2 {
		// A folder this high up holds more than one project.
		if parent := filepath.Dir(folder); strings.Count(parent, string(filepath.Separator)) >= 4 {
			folder = parent
		}
	}
	var found []string
	_ = filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if seen++; seen > nearbyEntries || time.Since(started) > nearbyTime {
			return fs.SkipAll
		}
		if err != nil {
			return nil
		}
		if entry.Name() == name && path != folder {
			found = append(found, path)
		}
		if entry.IsDir() {
			relative, _ := filepath.Rel(folder, path)
			if path != folder && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "node_modules" || entry.Name() == "target" || strings.Count(relative, string(filepath.Separator)) >= nearbyDepth) {
				return fs.SkipDir
			}
		}
		return nil
	})
	slices.SortStableFunc(found, func(a, b string) int { return cmp.Compare(shares(b, rest), shares(a, rest)) })
	return found[:min(len(found), 3)]
}

// shares counts the folders at the end of two paths that are the same.
func shares(a, b string) int {
	left, right := strings.Split(a, string(filepath.Separator)), strings.Split(b, string(filepath.Separator))
	n := 0
	for n < len(left) && n < len(right) && left[len(left)-1-n] == right[len(right)-1-n] {
		n++
	}
	return n
}
