package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func strictOpts(raw json.RawMessage, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

type agentOpts struct {
	Profile  contract.ProfileName `json:"profile"`
	Schema   json.RawMessage      `json:"schema"`
	Label    string               `json:"label"`
	Phase    string               `json:"phase"`
	Timeout  int                  `json:"timeout"` // seconds
	Worktree bool                 `json:"worktree"`
}

func (c *Crew) agentCall(ctx context.Context, call crewCall) crewReply {
	var opts agentOpts
	refused := strictOpts(call.Opts, &opts)
	var prompt string
	_ = json.Unmarshal(call.Payload, &prompt)
	c.mu.Lock()
	profiles := c.workflow.Profiles
	c.mu.Unlock()
	var profile *contract.WorkflowProfile
	for i := range profiles {
		if listed := &profiles[i]; opts.Profile == "" || listed.Name == opts.Profile {
			profile = listed
			break
		}
	}
	info := stepInfo{kind: contract.WorkflowStepAgent, label: opts.Label, phase: opts.Phase, profile: opts.Profile, detail: prompt}
	if opts.Worktree {
		info.feature = contract.WorkflowFeatureWorktree
	}
	if profile != nil {
		info.profile = profile.Name
	}
	reply := c.step(ctx, call, info, func(ctx context.Context, key string) stepOutcome {
		if err := c.waitUnpaused(ctx, key); err != nil {
			return stepOutcome{reason: "the run stopped"}
		}
		if refused != nil {
			return stepOutcome{reason: "agent options: " + refused.Error()}
		}
		if profile == nil {
			return stepOutcome{reason: fmt.Sprintf("profile %q is not in this workflow's meta.profiles", opts.Profile)}
		}
		if opts.Worktree {
			return c.treeWorker(ctx, key, info.name(), profile.Name, prompt, opts)
		}
		return c.worker(ctx, key, profile.Name, prompt, opts, c.config.Workdir)
	})
	if opts.Worktree {
		return c.restore(ctx, call, reply)
	}
	return reply
}

// notifySlotsChanged wakes workers waiting for a profile slot. The caller holds c.mu.
func (c *Crew) notifySlotsChanged() {
	close(c.slotsChanged)
	c.slotsChanged = make(chan struct{})
}

// acquireProfile reads the current model and limit when a worker can start, not when the script queued its call.
// Count workers even on uncapped profiles so a cap can be applied without interrupting them.
func (c *Crew) acquireProfile(ctx context.Context, name contract.ProfileName) (contract.WorkflowProfile, []contract.TextOnlyModel, func(), error) {
	for {
		c.mu.Lock()
		index := slices.IndexFunc(c.workflow.Profiles, func(p contract.WorkflowProfile) bool { return p.Name == name })
		if index < 0 || c.workflow.Profiles[index].Unavailable {
			c.mu.Unlock()
			return contract.WorkflowProfile{}, nil, nil, fmt.Errorf("profile %q is not available in this workflow", name)
		}
		profile := c.workflow.Profiles[index]
		if profile.MaxConcurrent == 0 || c.profileInUse[name] < profile.MaxConcurrent {
			c.profileInUse[name]++
			models := c.workflow.TextOnlyModels
			c.mu.Unlock()
			return profile, models, func() {
				c.mu.Lock()
				c.profileInUse[name]--
				c.notifySlotsChanged()
				c.mu.Unlock()
			}, nil
		}
		changed := c.slotsChanged
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return contract.WorkflowProfile{}, nil, nil, ctx.Err()
		}
	}
}

// worker runs one Pi to its final text, or to JSON that matches the schema.
func (c *Crew) worker(ctx context.Context, key string, profileName contract.ProfileName, prompt string, opts agentOpts, dir string) (out stepOutcome) {
	var schema *jsonschema.Schema
	if len(opts.Schema) > 0 {
		var err error
		if schema, err = compileSchema(opts.Schema); err != nil {
			return stepOutcome{reason: "schema: " + err.Error()}
		}
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return stepOutcome{reason: ctx.Err().Error()}
	}
	profile, models, release, err := c.acquireProfile(ctx, profileName)
	if err != nil {
		return stepOutcome{reason: err.Error()}
	}
	defer release()
	limit := c.timeout(opts.Timeout)
	pauseTime := &buildLock{}
	ctx, cancel := c.builds.timeout(ctx, limit, pauseTime.waited)
	defer cancel()
	folder := filepath.Join(c.config.State, "workers", key)
	if err := os.MkdirAll(folder, 0700); err != nil {
		return stepOutcome{reason: err.Error()}
	}
	defer os.RemoveAll(folder)
	data, err := json.Marshal(WorkerModels(key[:16], models...))
	if err != nil {
		return stepOutcome{reason: err.Error()}
	}
	if err := os.WriteFile(filepath.Join(folder, "models.json"), data, 0600); err != nil {
		return stepOutcome{reason: err.Error()}
	}
	worker, err := c.config.Open(ctx, profile, folder, dir, opts.Schema, schema)
	if err != nil {
		return stepOutcome{reason: "the worker did not start: " + err.Error()}
	}
	c.mu.Lock()
	worker.SetBeforeRequest(func(ctx context.Context) error {
		pauseTime.queue(1)
		defer pauseTime.queue(-1)
		return c.waitUnpaused(ctx, key)
	})
	c.workers[key] = worker
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.workers, key)
		c.mu.Unlock()
	}()
	file := worker.SessionFile()
	out.transcript, _ = filepath.Rel(c.config.Sessions, file)
	// Only the run page needs this, so a worker runs on without it.
	if err := c.config.Engine.WorkflowStepTranscript(ctx, contract.WorkflowStepTranscriptRequest{Key: key, Transcript: out.transcript}); err != nil {
		log.Printf("workflow step %s transcript: %v", key[:12], err)
	}
	defer func() {
		_ = worker.Close()
		c.config.Transcript.syncLogged(context.WithoutCancel(ctx), file)
	}()
	c.mu.Lock()
	turn, delivery := c.turn, c.delivery
	c.mu.Unlock()
	r := runForResult(ctx, schema, prompt, pigResultTool, func(text string) (contract.TurnEnded, error) {
		ended, err := worker.Start(ctx, turn, []contract.TurnInput{{Delivery: delivery, Text: text}}, func() {})
		c.settle(context.WithoutCancel(ctx), worker)
		return ended, err
	})
	ended, err := r.ended, r.err
	out.usage, out.rawText = r.usage, r.rawText
	switch {
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		out.reason = fmt.Sprintf("timed out after %s", limit)
	case r.value != nil:
		out.value = r.value
	case err != nil:
		out.reason = err.Error()
	case ended.Outcome != contract.TurnCompleted && !(schema != nil && ended.Cause == contract.CauseOutputLimit):
		out.reason = ended.Error
		if out.reason == "" {
			out.reason = "the worker's turn " + string(ended.Outcome)
		}
	case schema != nil:
		out.cause, out.reason = contract.CauseBadResult, fmt.Sprintf("no valid structured result after %d turns: %s", schemaAttempts, r.problem)
	case ended.Final == "":
		out.reason = "the worker ended with no text"
	default:
		out.value = ended.Final
	}
	return out
}
