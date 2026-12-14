package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/resident-labs/dyna/harness/agy/fakeagent"
)

func TestMain(m *testing.M) {
	if os.Getenv("VIBE_TEST_DISABLE_KEYRING") == "1" && os.Getenv("VIBE_HOME") != "" {
		fakeagent.RunVibe(os.Stdin, os.Stdout)
		return
	}
	if os.Getenv(fakeagent.EnvVar) != "" {
		fakeagent.Run(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func writeFakeAgyToken(t *testing.T, accountDir string) {
	t.Helper()
	appDir := filepath.Join(accountDir, "antigravity-acp")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "antigravity-oauth-token"), []byte("opaque-test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
}
