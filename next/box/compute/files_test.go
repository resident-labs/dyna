package compute

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "rules")
	if err := os.WriteFile(file, []byte("box"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := ReadFiles(t.Context(), "t", []string{dir, file, file, filepath.Join(dir, "absent")})
	if err != nil || len(data) != 1 || string(data[file]) != "box" {
		t.Fatal(data, err)
	}
	if err := os.Truncate(file, 53<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFiles(t.Context(), "t", []string{file}); err == nil {
		t.Fatal("oversized file read")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadFiles(ctx, "t", []string{file}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
