package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
)

const conversationFile = "conversation.json"

// Pin the exact native file to its runtime binding inside one activation.
// Never pick a file by date or fetch native state from the engine.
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

type conversationState struct {
	Owner conversationOwner
	File  string
}

func (t *Transcript) bindConversation(hello contract.RuntimeHello, file string) error {
	name := filepath.Base(file)
	if filepath.Dir(file) != t.dir || filepath.Ext(name) != ".jsonl" {
		return errors.New("conversation file outside session directory")
	}
	data, err := json.Marshal(conversationState{Owner: ownerOf(hello), File: name})
	if err != nil {
		return err
	}
	return writeSetupState(filepath.Join(t.dir, conversationFile), string(data))
}

func (t *Transcript) forgetConversation() {
	_ = os.Remove(filepath.Join(t.dir, conversationFile))
}

// openConversation either initializes a fresh session directory or reopens the
// bound native file after a park or crash, re-syncing from the engine's
// acknowledged transcript offset. Missing, mismatched or truncated local state
// returns provider.ErrStateLost; transient engine errors return untouched so
// the worker HOME stays intact for retry.
func (t *Transcript) openConversation(ctx context.Context, hello contract.RuntimeHello, resume bool) (string, error) {
	if !resume {
		return "", os.Mkdir(t.dir, 0700)
	}
	data, err := os.ReadFile(filepath.Join(t.dir, conversationFile))
	if err != nil {
		return "", provider.ErrStateLost
	}
	var state conversationState
	if err := json.Unmarshal(data, &state); err != nil {
		return "", provider.ErrStateLost
	}
	if state.Owner != ownerOf(hello) || state.File != filepath.Base(state.File) || filepath.Ext(state.File) != ".jsonl" {
		return "", provider.ErrStateLost
	}
	path := filepath.Join(t.dir, state.File)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", provider.ErrStateLost
	}
	resp, err := t.sink.TranscriptAppend(ctx, contract.TranscriptAppendRequest{Path: state.File, Offset: 0})
	if err != nil {
		return "", err
	}
	if resp.AckedOffset < 0 || resp.AckedOffset > info.Size() {
		return "", provider.ErrStateLost
	}
	t.mu.Lock()
	t.offsets[state.File] = resp.AckedOffset
	t.mu.Unlock()
	if resp.AckedOffset < info.Size() {
		if err := t.Sync(ctx, path); err != nil {
			return "", err
		}
	}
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
	data, err := json.Marshal(conversationState{Owner: ownerOf(hello), File: info.Name()})
	return err == nil && writeSetupState(filepath.Join(t.dir, conversationFile), string(data)) == nil
}
