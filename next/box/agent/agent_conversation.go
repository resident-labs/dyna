package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

// PiG can reopen a settled native file cheaply. Give it one idle minute
// after disconnect, in addition to any handoff window held by the engine.
func conversationIdle(harness contract.Harness) time.Duration {
	if harness == contract.HarnessPig {
		return time.Minute
	}
	return 10 * time.Minute
}

// A worker owns a single native generation. Each turn opens exactly the file
// the previous turn closed (or the supervisor's verified idle checkpoint).
// No file listing, transfer from compute or profile resolution is involved.
type openBoundAgent func(ctx context.Context, turn contract.AgentTurn, dir, resume string, schema *jsonschema.Schema, toolCall func()) (agentSession, error)

// A clean setup refusal is a failed attempt, not a dead provider or a lost
// generation. In particular the worker never claims to have started a prompt.
var errAgentSetup = errors.New("the provider could not confirm the agent session or model")

func serveAgentTurns(ctx context.Context, client *Client, hello contract.RuntimeHello, home string, open openBoundAgent) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	transcript := NewTranscript(client, filepath.Join(home, "sessions"))
	resume, err := transcript.openConversation(ctx, hello, provider.Resuming(ctx))
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var active *agentRunning
	var reporting context.CancelFunc
	var last contract.AgentID
	var parked bool
	provider.SetIdleCheck(ctx, conversationIdle(hello.Harness), func() bool {
		if !mu.TryLock() {
			return false
		}
		defer mu.Unlock()
		parked = active == nil && reporting == nil && resume != "" && transcript.checkpoint(hello, resume)
		return parked
	})
	for ctx.Err() == nil {
		var turns sync.WaitGroup
		var failed error
		var replaced <-chan struct{}
		read, detach := context.WithCancel(ctx)
		err = client.Channel(read, "", func(message contract.BoxMessage) error {
			mu.Lock()
			defer mu.Unlock()
			if parked || read.Err() != nil {
				return context.Canceled
			}
			switch m := message.Body.(type) {
			case contract.AgentTurn:
				if m.ID == "" || m.Conversation == nil || m.Conversation.Generation != hello.Generation || m.Profile.Model.ID != hello.Model.ID || m.Profile.Model.Provider != hello.Model.Provider {
					return errors.New("agent turn does not match this generation")
				}
				// Both workspace adapters reserve nil for main-session defaults.
				if !validAgentTools(m.Tools) {
					return errors.New("workflow needs explicit workspace tool grants")
				}
				if m.ID == last {
					return nil
				}
				if active != nil {
					return errors.New("agent turn overlaps a running turn")
				}
				last = m.ID
				if reporting != nil {
					// A successor on this generation proves the previous result
					// committed. Stop its redundant POST, not this new reader.
					reporting()
					mu.Unlock()
					turns.Wait()
					mu.Lock()
					reporting = nil
				}
				turnCtx, stop := agentContext(ctx, m)
				run := &agentRunning{turn: m, cancel: stop}
				if hello.Harness != contract.HarnessPig {
					run.resultTool = acpResultTool
				}
				active = run
				turns.Add(1)
				go func() {
					defer turns.Done()
					defer stop()
					file, ended, err := run.serveBound(turnCtx, client, hello, transcript, resume, open)
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						// The worker can stop while its terminal ACK is in flight.
						report, stopReport := context.WithTimeout(context.WithoutCancel(ctx), socketWait)
						if !ended.Abandoned {
							active, resume, reporting = nil, file, stopReport
						}
						mu.Unlock()
						next, reportErr := client.reportAgent(report, *ended)
						stopReport()
						mu.Lock()
						if last != m.ID {
							return
						}
						reporting = nil
						if m.Persist && !ended.Abandoned {
							// A stale retry or late ACK must not detach a reader
							// already delivering the next turn on a newer link.
							if errors.Is(reportErr, errAgentReportStale) {
								return
							}
							select {
							case <-next:
								return
							default:
							}
						}
						replaced, err = next, reportErr
					}
					if err == provider.ErrStateLost {
						transcript.forgetConversation()
					}
					active, failed = nil, err
					detach()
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
		if read.Err() == nil {
			cancel()
		}
		detach()
		turns.Wait()
		if failed != nil {
			return failed
		}
		if !errors.Is(err, context.Canceled) {
			return err
		}
		if replaced != nil {
			select {
			case <-ctx.Done():
			case <-replaced:
			}
		}
	}
	return nil
}

func (run *agentRunning) serveBound(ctx context.Context, client *Client, hello contract.RuntimeHello, t *Transcript, resume string, open openBoundAgent) (string, *contract.AgentEndedRequest, error) {
	turn := run.turn
	var schema *jsonschema.Schema
	if len(turn.Schema) > 0 {
		var err error
		schema, err = compileSchema(turn.Schema)
		if err != nil {
			return "", nil, err
		}
	}
	if resume != "" && !t.agentFileSettled(resume) {
		return "", nil, provider.ErrStateLost
	}
	var calls atomic.Int32
	session, err := open(ctx, turn, t.dir, resume, schema, func() { calls.Add(1) })
	if err == errAgentSetup {
		return resume, &contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Error: err.Error(), Fresh: resume == ""}, nil
	}
	if err != nil {
		return "", nil, err
	}
	file := session.SessionFile()
	if filepath.Dir(file) != t.dir || resume != "" && resume != file {
		return "", nil, errors.Join(errors.New("agent opened a different native file"), session.Close())
	}
	if resume == "" {
		if err := t.bindConversation(hello, file); err != nil {
			return "", nil, errors.Join(err, session.Close())
		}
	}
	started := contract.AgentStartedRequest{ID: turn.ID, Transcript: filepath.Base(file)}
	if info, err := os.Stat(file); err == nil {
		started.Offset = info.Size()
	}
	if err := client.AgentStarted(ctx, started); err != nil {
		return "", nil, errors.Join(err, session.Close())
	}
	ticks := time.NewTicker(transcriptInterval)
	defer ticks.Stop()
	progress, stop := context.WithCancel(ctx)
	synced := make(chan struct{})
	go func() { defer close(synced); t.Run(progress, ticks.C, func() []string { return []string{file} }) }()
	var abandoned atomic.Bool
	ended := run.play(ctx, session, turn, schema, &calls, resume == "", &abandoned)
	stop()
	<-synced
	if err := session.Close(); err == provider.ErrStateLost {
		// Retire this binding in the same transaction as the result. Waiting
		// for the worker to exit would let another named attempt reuse it.
		ended.Abandoned = true
	} else if err != nil {
		return "", nil, err
	}
	if abandoned.Load() {
		return "", nil, errors.New("agent did not settle after abort")
	}
	// Deliver the last bytes before the terminal result can retire the worker.
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentSettle)
	defer cancel()
	if err := t.Sync(syncCtx, file); err != nil {
		return "", nil, err
	}
	if !t.agentFileSettled(file) {
		return "", nil, errors.New("agent transcript did not settle")
	}
	return file, &ended, nil
}

var errAgentReportStale = errors.New("agent report conflicts with the replacement link")

func (client *Client) reportAgent(report context.Context, ended contract.AgentEndedRequest) (<-chan struct{}, error) {
	body, err := json.Marshal(ended)
	if err != nil {
		return nil, err
	}
	// Channel may have reconnected during this turn. Wait on the link that
	// actually carries the terminal POST, not the one that delivered the turn
	// or a successor that may already be connected when the POST returns.
	var first <-chan struct{}
	for delay := (backoff{}); ; {
		terminal := *client.http
		var replaced <-chan struct{}
		if links, ok := terminal.Transport.(interface {
			CurrentLink() (http.RoundTripper, <-chan struct{})
		}); ok {
			terminal.Transport, replaced = links.CurrentLink()
			if first == nil {
				first = replaced
			}
		}
		if _, err := postPinned(report, &terminal, contract.MethodAgentEnded, body, ""); err != nil {
			var rejected apiError
			if errors.As(err, &rejected) {
				// A's retry can beat delivery of B's prompt on B's link.
				if replaced != first && rejected.httpStatus == http.StatusConflict {
					return nil, errors.Join(errAgentReportStale, err)
				}
				return nil, err
			}
			if !delay.waitOr(report, replaced) {
				return nil, err
			}
			continue
		}
		if ended.Abandoned {
			return nil, provider.ErrStateLost
		}
		return replaced, nil
	}
}

// Only between turns, after the native session and periodic sync have joined.
func (t *Transcript) agentFileSettled(file string) bool {
	info, err := os.Lstat(file)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && t.offsets[filepath.Base(file)] == info.Size()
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
