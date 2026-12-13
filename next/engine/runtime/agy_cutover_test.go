package runtime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/store"
)

// A box of an agy profile mounts the host's agy program and sign-in until the Antigravity cutover begins, and never after.
func TestLegacyAgyMountsEndAtTheCutover(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(`{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"},
  "gem": {"provider": "google", "model": "gemini-3.8-flash", "allowedModels": ["gemini-3.8-flash"], "thinking": "low", "harness": "agy"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	profiles, err := engine.LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	b := &Boxes{Store: st, Pressure: engine.New(st, nil, profiles, time.Now)}
	if agy, err := b.legacyAgy(ctx, "gem"); err != nil || !agy {
		t.Fatalf("an agy box before the cutover: %v, %v", agy, err)
	}
	if agy, err := b.legacyAgy(ctx, "opus"); err != nil || agy {
		t.Fatalf("a Pi box: %v, %v", agy, err)
	}
	if _, err := st.BeginAgyCutover(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if agy, err := b.legacyAgy(ctx, "gem"); err != nil || agy {
		t.Fatalf("an agy box after the cutover began: %v, %v", agy, err)
	}
}
