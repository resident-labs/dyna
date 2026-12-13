package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/resident-labs/dyna/contract"
)

// Only the supervisor can grant a clean idle resume, and only within one
// activation. Pin the exact native file and the transcript offset the engine
// acknowledged. Never pick a file by date or fetch native state from the engine.
type conversationOwner struct {
	Session    contract.SessionID
	Generation string
	Harness    contract.Harness
	Provider   contract.ModelProvider
	Model      string
}

func ownerOf(hello contract.RuntimeHello) conversationOwner {
	return conversationOwner{hello.Session, hello.Generation, hello.Harness, hello.Model.Provider, hello.Model.ID}
}

type idleConversation struct {
	Owner    conversationOwner
	File     string
	Size     int64
	Modified int64
}

func (t *Transcript) openConversation(hello contract.RuntimeHello, resume bool) (string, error) {
	if !resume {
		return "", os.Mkdir(t.dir, 0700)
	}
	data, err := os.ReadFile(filepath.Join(t.dir, "idle.json"))
	if err != nil {
		return "", err
	}
	var state idleConversation
	if err := json.Unmarshal(data, &state); err != nil {
		return "", err
	}
	if state.Owner != ownerOf(hello) || state.File != filepath.Base(state.File) || filepath.Ext(state.File) != ".jsonl" || state.Size <= 0 {
		return "", errors.New("idle conversation does not match runtime binding")
	}
	path := filepath.Join(t.dir, state.File)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != state.Size || info.ModTime().UnixNano() != state.Modified {
		return "", errors.New("idle conversation file changed")
	}
	t.offsets[state.File] = state.Size
	return path, nil
}

// checkpoint is called only when the supervisor has detached the engine
// and the runner has no turn. A sync in progress or a missing tail keeps the
// worker alive so it can finish on reconnect.
func (t *Transcript) checkpoint(hello contract.RuntimeHello, file string) bool {
	if !t.mu.TryLock() {
		return false
	}
	defer t.mu.Unlock()
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || t.offsets[info.Name()] != info.Size() {
		return false
	}
	data, err := json.Marshal(idleConversation{Owner: ownerOf(hello), File: info.Name(), Size: info.Size(), Modified: info.ModTime().UnixNano()})
	return err == nil && writeSetupState(filepath.Join(t.dir, "idle.json"), string(data)) == nil
}
