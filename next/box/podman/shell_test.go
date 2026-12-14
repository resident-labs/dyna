package podman

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func shell(t *testing.T, input []byte, script string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"-c", script, "dyna"}, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	return cmd.Output()
}

func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}
