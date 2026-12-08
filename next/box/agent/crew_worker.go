package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	inputs := prompt
	var ended contract.TurnEnded
	var usage contract.Usage
	var value json.RawMessage
	var problem string
	for turns := 1; ; turns++ {
		ended, err = worker.Start(ctx, turn, []contract.TurnInput{{Delivery: delivery, Text: inputs}}, func() {})
		c.settle(context.WithoutCancel(ctx), worker)
		usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens = usage.InputTokens+ended.Usage.InputTokens, usage.OutputTokens+ended.Usage.OutputTokens, usage.CacheReadTokens+ended.Usage.CacheReadTokens, usage.CacheWriteTokens+ended.Usage.CacheWriteTokens
		out.rawText = cmp.Or(ended.LastText, out.rawText)
		tooLarge := ended.Outcome == contract.TurnFailed && ended.Cause == contract.CauseOutputLimit
		if schema == nil || ended.ToolResult != nil || err != nil || context.Cause(ctx) != nil || (ended.Outcome != contract.TurnCompleted && ended.Outcome != contract.TurnFailed) {
			break
		}
		problem = "the worker ended without a StructuredOutput call or a closing message"
		// Don't read the combined Final or truncated text. A steer can follow a complete reply, so check those replies
		// even when the last model request failed or hit its output limit.
		for i, text := range slices.Backward(ended.ClosingTexts) {
			data, mismatch := readResult(schema, text)
			if mismatch == "" {
				value = data
				break
			}
			if i == len(ended.ClosingTexts)-1 {
				problem = mismatch
			}
		}
		if tooLarge {
			problem = "the reply reached the output limit before it ended"
		}
		if value != nil || (ended.Outcome == contract.TurnFailed && !tooLarge) || turns >= schemaAttempts {
			break
		}
		inputs = "Your result was not accepted: " + problem + ".\n\n"
		if tooLarge {
			inputs += "The result is too large to return directly. Write it to a file in your working folder and return its path with StructuredOutput, in the shape the schema allows."
		} else {
			inputs += "Call StructuredOutput with a result matching the schema."
		}
	}
	out.usage = usage
	out.usage.Model = ended.Usage.Model
	switch {
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		out.reason = fmt.Sprintf("timed out after %s", limit)
	case ended.ToolResult != nil:
		out.value = ended.ToolResult
	case value != nil:
		out.value = value
	case err != nil:
		out.reason = err.Error()
	case ended.Outcome != contract.TurnCompleted && !(schema != nil && ended.Cause == contract.CauseOutputLimit):
		out.reason = ended.Error
		if out.reason == "" {
			out.reason = "the worker's turn " + string(ended.Outcome)
		}
	case schema != nil:
		out.cause, out.reason = contract.CauseBadResult, fmt.Sprintf("no valid structured result after %d turns: %s", schemaAttempts, problem)
	case ended.Final == "":
		out.reason = "the worker ended with no text"
	default:
		out.value = ended.Final
	}
	return out
}

// readResult reads a schema step's final text as its result: first the whole text,
// then the last fenced block, then the last balanced top-level JSON object or array.
// What is wrong comes back as the problem to tell the worker.
func readResult(schema *jsonschema.Schema, text string) (json.RawMessage, string) {
	text = strings.TrimSpace(text)
	raw := []byte(text)
	value, err := validateResult(schema, raw)
	if err == nil {
		return value, ""
	}
	problem := err
	block, hasBlock := lastFencedBlock(text)
	if hasBlock {
		if value, err := validateResult(schema, []byte(block)); err == nil {
			return value, ""
		} else {
			problem = err
		}
	}
	if candidate, ok := lastJSONContainer(raw); ok && len(candidate) != len(raw) && (!hasBlock || string(candidate) != block) {
		if value, err := validateResult(schema, candidate); err == nil {
			return value, ""
		} else {
			problem = err
		}
	}
	return nil, problem.Error()
}

// lastFencedBlock returns the trimmed body of the last closed backtick-fenced block in text.
func lastFencedBlock(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	var last string
	var found bool
	fenceLen := 0
	startLine := 0
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		ticks := 0
		for ticks < len(trimmed) && trimmed[ticks] == '`' {
			ticks++
		}
		if fenceLen == 0 {
			if ticks >= 3 && !strings.ContainsRune(trimmed[ticks:], '`') {
				fenceLen = ticks
				startLine = i + 1
			}
			continue
		}
		if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
			last = strings.TrimSpace(strings.Join(lines[startLine:i], "\n"))
			found = true
			fenceLen = 0
		}
	}
	return last, found
}

// lastJSONContainer scans from the end for the last balanced top-level JSON object or array in raw.
// Work is bounded linearly so adversarial input (unmatched quotes or nested non-JSON brackets)
// cannot go quadratic in the shared box agent process.
func lastJSONContainer(raw []byte) ([]byte, bool) {
	firstOpen := bytes.IndexAny(raw, "{[")
	if firstOpen < 0 {
		return nil, false
	}
	totalOpens := bytes.Count(raw[firstOpen:], []byte{'{'}) + bytes.Count(raw[firstOpen:], []byte{'['})
	budget := min(max(len(raw)*4, 4096), 8<<20)
	var stack []byte
	for end := len(raw) - 1; end > firstOpen && budget > 0; end-- {
		if raw[end] != '}' && raw[end] != ']' {
			continue
		}
		stack = stack[:0]
		inString := false
		start := -1
	scan:
		for i := end; i >= firstOpen; i-- {
			budget--
			if budget <= 0 {
				break scan
			}
			c := raw[i]
			if c == '"' {
				slashes := 0
				for j := i - 1; j >= firstOpen && raw[j] == '\\'; j-- {
					slashes++
				}
				if slashes%2 == 0 {
					inString = !inString
				}
				i -= slashes
				budget -= slashes
				continue
			}
			if inString {
				continue
			}
			switch c {
			case '}':
				stack = append(stack, '{')
				if len(stack) > totalOpens {
					break scan
				}
			case ']':
				stack = append(stack, '[')
				if len(stack) > totalOpens {
					break scan
				}
			case '{', '[':
				if len(stack) == 0 || stack[len(stack)-1] != c {
					break scan
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					start = i
					break scan
				}
			}
		}
		if start >= 0 {
			candidate := raw[start : end+1]
			budget -= len(candidate)
			if json.Valid(candidate) {
				return candidate, true
			}
		}
	}
	return nil, false
}

func compileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("schema.json", document); err != nil {
		return nil, err
	}
	return compiler.Compile("schema.json")
}
