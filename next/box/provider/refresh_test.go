package provider

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreIsSingleUseAndWaitsForStrictResume(t *testing.T) {
	storage := testScratch(t)
	homes := map[string]string{WorkerKey("session", "session-gen"): "conversation-123", WorkerKey("session", "named-gen"): "conversation-456"}
	for _, name := range homes {
		home := filepath.Join(storage.dir, name)
		if err := os.MkdirAll(filepath.Join(home, "cwd"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "native"), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "link"), []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(homes)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), ".outgoing")
	if err := os.WriteFile(source, data, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(source, filepath.Join(storage.dir, Incoming)); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, bad := range []string{"", "bad digest"} {
		if _, err := storage.restore(bad); err == nil {
			t.Fatal("adopted without launch grant")
		}
	}
	workers, err := storage.restore(digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.restore(digest); err == nil {
		t.Fatal("reused consumed grant")
	}
	binary := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(binary, []byte(`#!/bin/sh
set -eu
test "$DYNA_RESUME" = 1
test "$HOME" = "$TMPDIR"
test "$PWD" = "$HOME/cwd"
test "$(cat "$HOME/native")" = "${HOME##*/}"
test -S "$HOME/link"
exit 78
`), 0700); err != nil {
		t.Fatal(err)
	}
	m := manager{cgroup: testCgroup(t), ctx: t.Context(), binary: binary, scratch: storage, workers: workers, slots: make(chan struct{}, len(homes))}
	now := time.Now().Add(48 * time.Hour)
	m.expire(now)
	if len(m.slots) != 0 || m.attach(WorkerKey("session", "session-gen"), true, true) != AtCapacity {
		t.Fatal("unpublished HOME was run or expired")
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	m.expire(now)
	for key, name := range homes {
		if got := m.attach(key, true, false); got != filepath.Join(storage.dir, name, "link") {
			t.Fatalf("strict resume: %q", got)
		}
		w := m.workers[key]
		<-w.done
		if !w.clean || !w.parked {
			t.Fatal("fixture failed to resume original state")
		}
		if !m.retire(key) {
			t.Fatal("retirement refused")
		}
		if _, err := os.Stat(w.home); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("retired home survived")
		}
	}
}
