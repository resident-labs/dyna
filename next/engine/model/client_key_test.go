package model

import (
	"os"
	"path/filepath"
	"testing"
)

// The names of the tools that Claude sees come from this key, and they stand at the front of its prompt cache.
func TestClientKeyOutlivesAnEngineRestart(t *testing.T) {
	dir, auth := t.TempDir(), t.TempDir()
	start := func() string {
		t.Helper()
		p, err := NewProxy(dir, auth, "invented-management-key")
		if err != nil {
			t.Fatal(err)
		}
		p.Listener.Close()
		if info, err := os.Stat(p.Config); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("configuration: %v %v", info, err)
		}
		if stored := storedClientKey(p.Config); stored != p.clientKey {
			t.Fatal("the configuration does not hold the key in use")
		}
		return p.clientKey
	}
	first := start()
	if start() != first {
		t.Fatal("a restart changed the key")
	}
	// Anything but the one key that NewProxy writes gets a new one.
	for _, broken := range []string{"", "api-keys: []", "api-keys: [short]", "api-keys: [" + first + ", " + first + "]", "{"} {
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(broken), 0600); err != nil {
			t.Fatal(err)
		}
		if key := start(); key == first || len(key) != 64 {
			t.Fatalf("%q gave the key %d bytes long", broken, len(key))
		}
	}
}
