package compute

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/resident-labs/dyna/contract"
)

// ReadFiles is the box side of harness.ReadFiles. The batch limit leaves
// room for project instructions alongside a 50 MiB native attachment budget.
func ReadFiles(ctx context.Context, _ contract.TurnID, paths []string) (map[string][]byte, error) {
	remaining := int64(52 << 20)
	files := make(map[string][]byte)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := files[path]; ok {
			continue
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			continue
		}
		if info.Size() > remaining {
			f.Close()
			return nil, errors.New("prompt files exceed 52 MiB")
		}
		data, err := io.ReadAll(io.LimitReader(f, remaining+1))
		f.Close()
		if err != nil {
			continue
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return nil, errors.New("prompt files exceed 52 MiB")
		}
		files[path] = data
	}
	return files, nil
}
