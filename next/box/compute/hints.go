package compute

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"golang.org/x/text/unicode/norm"

	"github.com/resident-labs/dyna/contract"
)

// A failed file call says what it needed to know: a failed edit shows the text that is there, and a missing file what exists
// near it. An agent then corrects the call without another read or search.

const (
	hintTime      = 150 * time.Millisecond // all the work of one hint; when it runs out, the hint leaves out what it could not check
	hintFileBytes = 1 << 20                // larger files get no hint
	hintLines     = 14                     // lines of the file that a failed edit shows
	hintLineChars = 240                    // characters of each
	hintPlaces    = 6                      // places or paths that a hint lists
	nearbyDepth   = 4                      // levels that the search for a file of the same name goes down
	nearbyEntries = 4000                   // entries it looks at
	folderEntries = 1000                   // entries it reads of one folder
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
	until := time.Now().Add(hintTime)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		more = missingHint(path, until)
	} else if failed := failedPiece.FindStringSubmatch(*said); failed != nil && tool.Name == "edit" {
		times, _ := strconv.Atoi(failed[1])
		piece, _ := strconv.Atoi(failed[2])
		if text, ok := hintFile(path); ok && piece < len(input.Edits) && len(input.Edits[piece].OldText) <= hintFileBytes {
			old := lineEnds.Replace(input.Edits[piece].OldText)
			if times > 0 {
				more = repeatedHint(text, old, times)
			} else {
				more = closestHint(text, old, until)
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

// failedPiece reads how often the text of a failed edit was found, if at all, and which piece it was of several.
var failedPiece = regexp.MustCompile(`^(?:Could not find|Found (\d+) occurrences of) (?:edits\[(\d+)\]|the (?:exact )?text)`)

func hintFile(path string) (string, bool) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(file, hintFileBytes+1))
	return lineEnds.Replace(string(data)), err == nil && len(data) <= hintFileBytes
}

// lineEnds gives a text the line ends that PiG's edit compares.
var lineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// matched is the text as PiG's edit compares it: without spaces at the ends of lines, and with typographic quotes, dashes and
// spaces as plain ones. It has the same lines.
func matched(text string) string {
	lines := strings.Split(norm.NFKC.String(text), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRightFunc(line, unicode.IsSpace)
	}
	return plain.Replace(strings.Join(lines, "\n"))
}

var plain = strings.NewReplacer("‘", "'", "’", "'", "‚", "'", "‛", "'", "“", "\"", "”", "\"", "„", "\"", "‟", "\"",
	"\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2015", "-", "\u2212", "-")

// repeatedHint lists where the text stands, each place with the line before it, which tells the places apart. It lists nothing
// if it does not find the text as often as the edit did.
func repeatedHint(text, old string, times int) string {
	lines := strings.Split(text, "\n")
	text, old = matched(text), matched(old)
	if old == "" || strings.Count(text, old) != times {
		return ""
	}
	var places []string
	for from := 0; len(places) < min(times, hintPlaces); {
		at := from + strings.Index(text[from:], old)
		from = at + len(old)
		line := strings.Count(text[:at], "\n")
		place := "line " + strconv.Itoa(line+1)
		if line > 0 {
			place += ", after: " + short(lines[line-1])
		}
		places = append(places, place)
	}
	if times > hintPlaces {
		places = append(places, fmt.Sprintf("and %d more", times-hintPlaces))
	}
	return "It starts at:\n" + strings.Join(places, "\n")
}

// closestHint shows the place in the file that is most like the text, from just before the first line that differs.
func closestHint(text, old string, until time.Time) string {
	old = strings.Trim(old, "\n")
	rawFile, rawWant := strings.Split(strings.TrimSuffix(text, "\n"), "\n"), strings.Split(old, "\n")
	file, want := strings.Split(matched(strings.TrimSuffix(text, "\n")), "\n"), strings.Split(matched(old), "\n")
	if len(file) != len(rawFile) || len(want) != len(rawWant) {
		return ""
	}
	start, like, done := closest(file, want, until)
	if !done {
		return ""
	}
	if !like {
		return fmt.Sprintf("Nothing in the file is like it. The file has %d lines.", len(file))
	}
	same := func(at, i int) bool {
		return at >= 0 && at < len(file) && sameLine(file[at], want[i], i == 0, i == len(want)-1)
	}
	// A line too many or too few further down moves the place the other lines agree on, so the text starts at its first line.
	for away := range min(len(want), 50) {
		if same(start-away, 0) {
			start -= away
			break
		}
		if same(start+away, 0) {
			start += away
			break
		}
	}
	differs := -1
	for i := range want {
		if !same(start+i, i) {
			differs = i
			break
		}
	}
	if differs < 0 {
		return ""
	}
	at := start + differs
	var b strings.Builder
	fmt.Fprintf(&b, "The closest place is line %d. ", max(start, 0)+1)
	switch {
	case at < 0:
		fmt.Fprintf(&b, "This line of oldText isn't there:\n%s\n", short(rawWant[differs]))
	case at >= len(file):
		fmt.Fprintf(&b, "The file ends before this line of oldText:\n%s\n", short(rawWant[differs]))
	case strings.Join(strings.Fields(file[at]), " ") == strings.Join(strings.Fields(want[differs]), " "):
		fmt.Fprintf(&b, "Line %d differs only in its spaces: the file has %q, oldText has %q.\n", at+1, short(rawFile[at]), short(rawWant[differs]))
	default:
		fmt.Fprintf(&b, "Line %d is the first that differs. oldText has:\n%s\n", at+1, short(rawWant[differs]))
	}
	first := max(0, min(at, len(file)-1)-3)
	last := min(len(file), first+hintLines, max(start+len(want)+1, at+3))
	fmt.Fprintf(&b, "The file's lines %d to %d:\n", first+1, last)
	for _, line := range rawFile[first:last] {
		b.WriteString(short(line) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// sameLine says whether the edit takes the two lines as equal: its text may begin in the middle of its first line and stop in
// the middle of its last.
func sameLine(file, want string, first, last bool) bool {
	switch {
	case first && last:
		return strings.Contains(file, want)
	case first:
		return strings.HasSuffix(file, want)
	case last:
		return strings.HasPrefix(file, want)
	default:
		return file == want
	}
}

// closest finds where in the file the wanted lines would start, if anything is like them. Each wanted line votes for the starts
// at which the file has the same line, and a rare line's vote weighs more. If too little of the text agrees on one start, the
// longest wanted line picks the line that shares most of its words. It is not done if the time ran out.
func closest(file, want []string, until time.Time) (start int, like, done bool) {
	late := func(i int) bool { return i%256 == 0 && time.Now().After(until) }
	bare := func(line string) string { return strings.Join(strings.Fields(line), " ") }
	at := map[string][]int{}
	for i, line := range file {
		if late(i) {
			return 0, false, false
		}
		if line = bare(line); len(line) > 2 && len(at[line]) < 200 {
			at[line] = append(at[line], i)
		}
	}
	votes, agree := map[int]float64{}, map[int]int{}
	total, longest, length := 0, 0, 0
	for i, line := range want {
		if late(i) {
			return 0, false, false
		}
		line = bare(line)
		total += len(line)
		if len(line) > length {
			longest, length = i, len(line)
		}
		for _, place := range at[line] {
			votes[place-i] += float64(min(len(line), 80)) / float64(len(at[line]))
			agree[place-i] += len(line)
		}
	}
	most := 0.0
	for place, weight := range votes {
		if weight > most || weight == most && place < start {
			start, most = place, weight
		}
	}
	if most > 0 && agree[start]*5 >= total {
		return start, true, true
	}
	wanted := words(want[longest])
	most = 0
	for i, line := range file {
		if late(i) {
			return 0, false, false
		}
		has, shared := words(line), 0
		for word := range has {
			if wanted[word] {
				shared++
			}
		}
		if part := float64(shared) / float64(max(len(wanted), len(has), 1)); part > most {
			start, most = i-longest, part
		}
	}
	return start, most >= 0.5, true
}

func words(line string) map[string]bool {
	set := map[string]bool{}
	for word := range strings.FieldsFuncSeq(line, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		set[word] = true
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
func missingHint(path string, until time.Time) string {
	folder, rest := path, ""
	for {
		info, err := os.Stat(folder)
		if err == nil && !info.IsDir() {
			return folder + " is a file, not a folder."
		}
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) || filepath.Dir(folder) == folder {
			return ""
		}
		if target, err := os.Readlink(folder); err == nil {
			return folder + " is a broken link to " + target + "."
		}
		folder, rest = filepath.Dir(folder), filepath.Join(filepath.Base(folder), rest)
	}
	next, _, deeper := strings.Cut(rest, string(filepath.Separator))
	var b strings.Builder
	if deeper {
		fmt.Fprintf(&b, "The nearest folder that exists is %s.", folder)
	}
	search := nearbySearch{until: until, left: nearbyEntries, read: map[string][]fs.DirEntry{}}
	entries, all := search.list(folder)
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
	case all && len(names) == 0:
		b.WriteString(" The folder is empty.")
	case all && len(names) <= hintPlaces*2:
		b.WriteString(" The folder has: " + strings.Join(names, ", ") + ".")
	case len(alike) > 0:
		b.WriteString(" The folder has, among others: " + strings.Join(alike[:min(len(alike), hintPlaces)], ", ") + ".")
	}
	same := search.find(folder, rest)
	if len(same) == 0 {
		top := folder
		for range 2 {
			// A folder this high up holds more than one project.
			if parent := filepath.Dir(top); strings.Count(parent, string(filepath.Separator)) >= 4 {
				top = parent
			}
		}
		same = search.find(top, rest)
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

// nearbySearch reads folders until its time or its number of entries runs out.
type nearbySearch struct {
	until time.Time
	left  int
	read  map[string][]fs.DirEntry
}

// list is what a folder holds, in order, and whether that is all of it.
func (s *nearbySearch) list(folder string) (entries []fs.DirEntry, all bool) {
	if entries, ok := s.read[folder]; ok {
		return entries, false
	}
	file, err := os.Open(folder)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	for err == nil && len(entries) < folderEntries && s.left > 0 && time.Now().Before(s.until) {
		var batch []fs.DirEntry
		batch, err = file.ReadDir(min(100, s.left))
		s.left -= len(batch)
		entries = append(entries, batch...)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	s.read[folder] = entries
	return entries, err == io.EOF
}

// find looks below the folder, nearest levels first, for the whole missing part, as when a path left out the repository's
// folder, and for its last name. The paths that end most like the missing one come first.
func (s *nearbySearch) find(top, rest string) []string {
	var found []string
	add := func(path string) {
		if _, err := os.Stat(path); err == nil && !slices.Contains(found, path) {
			found = append(found, path)
		}
	}
	level := []string{top}
	for depth := 0; depth <= nearbyDepth && len(level) > 0; depth++ {
		var below []string
		for _, folder := range level {
			if s.left <= 0 || time.Now().After(s.until) {
				break
			}
			if s.left--; depth > 0 {
				add(filepath.Join(folder, rest))
			}
			entries, _ := s.list(folder)
			for _, entry := range entries {
				name := entry.Name()
				if name == filepath.Base(rest) {
					add(filepath.Join(folder, name))
				}
				if entry.IsDir() && !strings.HasPrefix(name, ".") && name != "node_modules" && name != "target" {
					below = append(below, filepath.Join(folder, name))
				}
			}
		}
		level = below
	}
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
