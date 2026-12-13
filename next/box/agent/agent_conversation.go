package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// A worker owns a single native generation. Each turn opens exactly the file
// the previous turn closed (or the supervisor's verified idle checkpoint).
// No file listing, transfer from compute or profile resolution is involved.
type openBoundAgent func(ctx context.Context, turn contract.AgentTurn, dir, resume string, toolCall func()) (agentSession, error)

func serveAgentTurns(ctx context.Context, client *Client, hello contract.RuntimeHello, home string, open openBoundAgent) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	transcript := NewTranscript(client, filepath.Join(home, "sessions"))
	resume, err := transcript.openConversation(hello, provider.Resuming(ctx))
	if err != nil {
		if provider.Resuming(ctx) {
			return provider.ErrStateLost
		}
		return err
	}
	var mu sync.Mutex
	var active *agentRunning
	var last contract.AgentID
	var parked bool
	provider.SetIdleCheck(ctx, func() bool {
		if !mu.TryLock() {
			return false
		}
		defer mu.Unlock()
		parked = active == nil && resume != "" && transcript.checkpoint(hello, resume)
		return parked
	})
	var turns sync.WaitGroup
	var failed error
	err = client.Channel(ctx, "", func(message contract.BoxMessage) error {
		mu.Lock()
		defer mu.Unlock()
		if parked || ctx.Err() != nil {
			return context.Canceled
		}
		switch m := message.Body.(type) {
		case contract.AgentTurn:
			if m.ID == "" || m.Conversation == nil || m.Conversation.Generation != hello.Generation || m.Profile.Model.ID != hello.Model.ID || m.Profile.Model.Provider != hello.Model.Provider {
				return errors.New("agent turn does not match this generation")
			}
			if m.ID == last {
				return nil
			}
			if active != nil {
				return errors.New("agent turn overlaps a running turn")
			}
			last = m.ID
			turnCtx, stop := context.WithTimeout(ctx, time.Duration(m.TimeoutMS)*time.Millisecond)
			run := &agentRunning{turn: m, cancel: stop}
			active = run
			turns.Add(1)
			go func() {
				defer turns.Done()
				defer stop()
				file, err := run.serveBound(turnCtx, client, transcript, resume, open)
				mu.Lock()
				resume = file
				active = nil
				if err != nil {
					failed = err
					cancel()
				}
				mu.Unlock()
			}()
		case contract.AgentStop:
			if active != nil && active.turn.ID == m.ID {
				active.cancel()
			}
		case contract.Workflow2Steer:
			if active != nil {
				active.addInput(ctx, m.Text)
			}
		default:
			return fmt.Errorf("unsupported agent message %T", m)
		}
		return nil
	}, func(bool) {})
	cancel()
	turns.Wait()
	if failed != nil {
		return failed
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (run *agentRunning) serveBound(ctx context.Context, client *Client, t *Transcript, resume string, open openBoundAgent) (string, error) {
	turn := run.turn
	var schema *jsonschema.Schema
	if len(turn.Schema) > 0 {
		var err error
		schema, err = compileSchema(turn.Schema)
		if err != nil {
			return "", err
		}
	}
	var calls atomic.Int32
	session, err := open(ctx, turn, t.dir, resume, func() { calls.Add(1) })
	if err != nil {
		return "", err
	}
	file := session.SessionFile()
	if filepath.Dir(file) != t.dir || resume != "" && resume != file {
		return "", errors.Join(errors.New("agent opened a different native file"), session.Close())
	}
	started := contract.AgentStartedRequest{ID: turn.ID, Transcript: filepath.Base(file)}
	if info, err := os.Stat(file); err == nil {
		started.Offset = info.Size()
	}
	if err := client.AgentStarted(ctx, started); err != nil {
		return "", errors.Join(err, session.Close())
	}
	ticks := time.NewTicker(transcriptInterval)
	defer ticks.Stop()
	progress, stop := context.WithCancel(ctx)
	go t.Run(progress, ticks.C, func() []string { return []string{file} })
	var abandoned atomic.Bool
	ended := run.play(ctx, session, turn, schema, &calls, resume == "", &abandoned)
	stop()
	if err := session.Close(); err != nil {
		return "", err
	}
	if abandoned.Load() {
		return "", errors.New("agent did not settle after abort")
	}
	// Deliver the last bytes before the terminal result can retire the worker.
	report, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentSettle)
	defer cancel()
	if err := t.Sync(report, file); err != nil {
		return "", err
	}
	body, err := json.Marshal(ended)
	if err != nil {
		return "", err
	}
	if _, err := client.post(report, contract.MethodAgentEnded, body); err != nil {
		return "", err
	}
	return file, nil
}

func remoteAgentPost(remote compute.Dispatcher, id contract.AgentID) sendAgentPost {
	return func(ctx context.Context, call, text string, paths []string) error {
		args, err := json.Marshal(struct {
			Text  string   `json:"text"`
			Paths []string `json:"paths,omitempty"`
		}{text, paths})
		if err != nil {
			return err
		}
		result := remote.Call(ctx, contract.ToolRequest{Turn: contract.TurnID(id), Call: call, Root: call, Tool: "post", Args: args})
		if result.Error != "" {
			return errors.New(result.Error)
		}
		if result.IsError {
			return errors.New("compute could not post to the parent")
		}
		return nil
	}
}
