package provider

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// ConversationState is the existing private sessions/conversation.json format.
// A refresh matches the owner of the exact file, never a transcript by date.
type ConversationState struct {
	Owner ConversationOwner
	File  string
}

type ConversationOwner struct {
	Session    contract.SessionID
	Generation string
	Harness    contract.Harness
	Provider   contract.ModelProvider
	Model      string
}

func WorkerKey(session contract.SessionID, generation string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q:%q", session, generation)))
}

const (
	Incoming     = ".incoming"
	Restored     = ".restored"
	parkLifetime = 24 * time.Hour
)

// Only an explicit launch can consume the manifest pinned by the host. It
// contains key -> original HOME basename, not native state or account data.
// Renaming it before accepting a link makes the grant single-use on restart.
func (s scratch) restore(digest string) (map[string]*worker, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	workers := make(map[string]*worker)
	if digest == "" {
		if len(entries) != 0 {
			return nil, errors.New("expected empty provider scratch")
		}
		// Only an empty launch needs a probe. During a refresh the grant
		// rename itself proves write access and leaves no probe to roll back.
		probe, err := os.MkdirTemp(s.dir, ".probe-")
		if err != nil || os.Remove(probe) != nil {
			return nil, errors.New("provider scratch unavailable")
		}
		return workers, nil
	}
	refused := errors.New("invalid provider refresh manifest")
	path := filepath.Join(s.dir, Incoming)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 2 {
		return nil, refused
	}
	data, err := os.ReadFile(path)
	var homes map[string]string
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != digest || json.Unmarshal(data, &homes) != nil || len(homes)+1 != len(entries) {
		return nil, refused
	}
	for key, name := range homes {
		if !strings.HasPrefix(name, "conversation-") || filepath.Base(name) != name {
			return nil, refused
		}
		home := filepath.Join(s.dir, name)
		if info, err := os.Lstat(home); err != nil || !info.IsDir() {
			return nil, refused
		}
		// Nothing runs or consumes a worker slot until an ordinary resume.
		w := &worker{home: home, clean: true, parked: true, cancel: func() {}, done: make(chan struct{})}
		close(w.done)
		workers[key] = w
	}
	if err := os.Rename(path, filepath.Join(s.dir, Restored)); err != nil {
		return nil, err
	}
	return workers, nil
}
