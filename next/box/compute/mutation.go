package compute

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/durable/tools"
	"github.com/resident-labs/dyna/contract"
)

// PiG returns a display diff for edit but only a receipt for write. Include
// the pre-write snapshot in the same per-path critical section as the tool.
// PiG's internal mutation queue covers only Execute, not the snapshot.
func (e *Executor) mutate(ctx context.Context, dir string, tool extension.ToolDefinition, req contract.ToolRequest, args json.RawMessage) contract.ToolResult {
	var input struct{ Path, Content string }
	if err := json.Unmarshal(args, &input); err != nil {
		return execute(ctx, tool, req, args)
	}
	path, err := normalizePiGPath(input.Path, dir)
	if err != nil {
		return execute(ctx, tool, req, args)
	}
	key := resolvePathBestEffort(path)
	done := make(chan struct{})
	for {
		prev, busy := e.mutations.LoadOrStore(key, done)
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return contract.ToolResult{Error: NotRun}
		case <-prev.(chan struct{}):
		}
	}
	defer close(done)
	defer e.mutations.Delete(key)
	if req.Tool == "edit" {
		return hint(tool, dir, args, execute(ctx, tool, req, args))
	}
	if !diffable(input.Content) {
		return execute(ctx, tool, req, args)
	}
	before, ok := writeSnapshot(path)
	result := execute(ctx, tool, req, args)
	if ok && result.Error == "" && !result.IsError && before != input.Content && len(result.Details) == 0 {
		diff, _ := tools.GenerateDiffString(before, input.Content)
		result.Details, _ = json.Marshal(map[string]string{"diff": diff})
	}
	return result
}

// A preview is best effort. Don't open devices or pipes, or run a quadratic
// line diff on an arbitrarily large rewrite.
const maxDiffBytes = 256 << 10

func diffable(text string) bool {
	return len(text) <= maxDiffBytes && !strings.ContainsRune(text, 0) && utf8.ValidString(text) && strings.Count(text, "\n") <= 4000
}

func writeSnapshot(path string) (string, bool) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", true
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDiffBytes {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxDiffBytes+1))
	text := string(data)
	return text, err == nil && diffable(text)
}
