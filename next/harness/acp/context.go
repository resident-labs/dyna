package acp

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/resident-labs/dyna/contract"
)

// SectionHunks is the change from one text of a context entry to the next as PiG words it (tools.UnifiedHunks with three
// lines of context): unified hunks without file headers, each range as start,length, and no final newline.
func SectionHunks(before, after string) string {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	span := func(start, stop int) string {
		// A range of no lines starts at the line before it.
		if stop == start {
			return strconv.Itoa(start) + ",0"
		}
		return strconv.Itoa(start+1) + "," + strconv.Itoa(stop-start)
	}
	var lines []string
	for _, group := range difflib.NewMatcherWithJunk(a, b, false, nil).GetGroupedOpCodes(3) {
		first, last := group[0], group[len(group)-1]
		lines = append(lines, "@@ -"+span(first.I1, last.I2)+" +"+span(first.J1, last.J2)+" @@")
		for _, op := range group {
			if op.Tag == 'e' {
				for _, line := range a[op.I1:op.I2] {
					lines = append(lines, " "+line)
				}
				continue
			}
			for _, line := range a[op.I1:op.I2] {
				lines = append(lines, "-"+line)
			}
			for _, line := range b[op.J1:op.J2] {
				lines = append(lines, "+"+line)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// RestoreSkills promotes the main conversation's successful skill reads and
// resolves them against today's grants. Never reconstruct instructions from
// ACP tool output, a saved transcript or paths a model supplied.
type RestoreSkills func(context.Context) ([]contract.ContextSection, error)

// AfterCompaction replaces the snapshot the runner got before promotion.
// An empty result revokes the old section. Keep the RPC off the notification
// reader and bound it even when the caller has no turn deadline.
func (restore RestoreSkills) AfterCompaction(ctx context.Context, sections []contract.ContextSection) ([]contract.ContextSection, error) {
	limited, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	fresh, err := restore(limited)
	if err != nil {
		return nil, err
	}
	if err := limited.Err(); err != nil {
		return nil, err
	}
	sections = slices.DeleteFunc(slices.Clone(sections), func(s contract.ContextSection) bool { return s.Key == contract.ContextLoadedSkills })
	return append(sections, fresh...), nil
}
