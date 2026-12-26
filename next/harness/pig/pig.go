// Package pig runs a session of PiG, the Go port of Pi, inside the box agent's own process.
package pig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/mcpext"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
)

// Config is what a session runs with. AgentDir holds models.json, settings.json, the skills folder and the
// global AGENTS.md, as Pi's agent folder does. The packages in its settings.json load with their skills, prompt templates
// and extensions; their extensions run in PiG's subprocess extension host on the system node, started only when a
// package has one.
type Config struct {
	// RestoreSkills resolves previously read skill names against current grants.
	RestoreSkills     func(context.Context) ([]contract.ContextSection, error)
	Dir               string // the working directory: a session's checkout, or a worker's tree
	AgentDir          string
	SessionDir        string
	Model             contract.ModelChoice
	Instructions      string // the initial system prompt
	ModelInstructions string // the current model's host prompt section
	// New starts a session file of its own. Without it the session continues the newest file in SessionDir, as a
	// restarted box does.
	New bool
	// Resume is the session file to continue, in place of the newest in SessionDir. It is for a caller that knows which file holds the
	// conversation; New wins over it.
	Resume string
	// CompactTokens is the context size at which the session compacts itself; zero leaves it to the model's window.
	CompactTokens int
	// ModelsFile is the models.json the session reads in place of AgentDir's.
	ModelsFile string
	// Extensions load before package extensions and win name clashes.
	Extensions []extension.InlineExtension
	// Servers are the MCP servers of the agent's tools.
	Servers []acp.MCPServer
	// ReadBatch tracks sibling calls for this session's MCP read tool.
	ReadBatch *ReadBatch
	// Notice reports extension warnings and package load failures outside a turn.
	Notice func(string)
	// Tools is the exact list of tools the session has, and no others, in a resumed conversation too. Empty keeps the
	// box's usual set. Bare loads no ambient extensions, skills, instructions or prompts.
	Tools []string
	Bare  bool
	// SkipBuiltinTools removes PiG’s native workspace tools from the registry.
	// Provider workers accept only tools registered by their remote extensions.
	SkipBuiltinTools bool
	// Workflow workers have no engine delivery queue to replay unread steers on the next turn.
	Workflow bool
	// ResultTool names a workflow step's return tool, which Extensions registers. On success its JSON details end the turn and become the result.
	// Workers with a result tool also retain the individual closing messages for a text fallback.
	ResultTool string
	// TaskCompleted checks whether this turn's task lead ended its own task.
	TaskCompleted func(contract.TurnID) bool
	// ShellPrefix runs ahead of every command of PiG's built-in bash tool, in the same shell, as an agent's environment.
	ShellPrefix string
}

// Harness drives one retained PiG session.
type Harness struct {
	// Activity hears what the turn is doing: each tool call, and a compaction.
	Activity func(contract.TurnID, contract.ActivityKind, string)
	// Finished hears each call of a parallel batch as it ends, before the batch writes its results together.
	Finished func(contract.TurnID, contract.ToolFinished)
	services *coding.AgentSessionServices
	models   *coding.ModelRuntime // the runtime a ModelsFile made, which the services leave to their owner; nil without one
	session  *coding.Session
	stop     func()
	sends    sync.WaitGroup // the turns' sends, which Close waits for
	done     chan struct{}
	closing  sync.Once
	// Model guidance and the last snapshot are replaced only between turns.
	modelInstructions string
	sections          []contract.ContextSection
	resultTool        string // empty outside a workflow schema step
	initialTools      []string

	mu          sync.Mutex
	turn        *turn // the turn running now, nil between turns
	sessionFile string

	delivered deliveries

	// queue orders inputs against the end of a run: Steer and FollowUp queue only while running, and the run's end clears
	// the queue. It is not mu, which the session's listener takes while a steer emits its queue update.
	queue   sync.Mutex
	running atomic.Bool
}

var _ harness.Harness = (*Harness)(nil)

// ReadMaxLines and ReadMaxBytes cap what one read returns, here and in the box's tool executor.
const (
	ReadMaxLines = 1000
	ReadMaxBytes = 25 << 10
)

// Open starts the session, continuing the newest one in the session folder if there is one.
func Open(ctx context.Context, c Config) (*Harness, error) {
	var models *coding.ModelRuntime
	if c.ModelsFile != "" {
		file := &c.ModelsFile
		var err error
		if models, err = coding.CreateModelRuntime(ctx, coding.CreateModelRuntimeOptions{AuthPath: filepath.Join(c.AgentDir, "auth.json"), ModelsPath: &file}); err != nil {
			return nil, err
		}
	}
	services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:          c.Dir,
		AgentDir:     c.AgentDir,
		ModelRuntime: models,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			ExtensionFactories: append(c.Extensions, tools(c.AgentDir, c.Servers)),
			// The first extension to register a tool name keeps it, so the inline ones, Dyna's, load ahead of the packages'.
			InlineExtensionsFirst: true,
			// The engine's text is the whole head: it replaces the preamble, tools and rules, and the empty, non-nil list keeps PiG from reading APPEND_SYSTEM.md.
			SystemPrompt:       &c.Instructions,
			AppendSystemPrompt: []string{},
			NoExtensions:       c.Bare,
			NoSkills:           c.Bare,
			NoPromptTemplates:  c.Bare,
			NoContextFiles:     c.Bare,
		},
	})
	if err != nil {
		models.Close()
		return nil, err
	}
	if err := boundModelRetries(services.SettingsManager()); err != nil {
		services.Close()
		models.Close()
		return nil, err
	}
	// Pi reads its steer queue after each tool batch, and "all" takes every steer queued since as one batch, where its default
	// takes one per model request. Every session takes them together, whatever its settings file holds or lacks.
	services.SettingsManager().ApplyOverrides(coding.Settings{SteeringMode: "all", CommandPrefix: c.ShellPrefix})
	if c.Notice != nil {
		for _, failed := range services.ResourceLoader().GetExtensions().Errors {
			c.Notice(fmt.Sprintf("extension %s failed to load: %s", failed.Path, failed.Error))
		}
	}
	h := &Harness{services: services, models: models, done: make(chan struct{}), modelInstructions: c.ModelInstructions}
	if err := h.start(ctx, c); err != nil {
		h.release()
		return nil, err
	}
	return h, nil
}

// tools connects the session to the MCP servers of its tools, which keep their plain names and are active from the start.
func tools(agentDir string, servers []acp.MCPServer) extension.InlineExtension {
	var entries []mcpext.McpServerEntry
	for _, server := range servers {
		var headers []string
		for name, value := range server.Headers {
			headers = append(headers, name, value)
		}
		entries = append(entries, mcpext.McpServerEntry{Name: server.Name, Config: extension.McpServerConfig{
			Type: "http", URL: server.URL, Headers: extension.NewOrderedStrings(headers...), Exposure: extension.McpExposureDirect,
		}})
	}
	return extension.NamedInlineExtension{Name: "tools", Factory: mcpext.CreateMcpExtension(mcpext.Options{
		Host:       true,
		AgentDir:   agentDir,
		LoadConfig: func(context.Context) mcpext.LoadedMcpConfig { return mcpext.LoadedMcpConfig{Servers: entries} },
	})}
}

// release closes the services, and the model runtime that was made for them.
func (h *Harness) release() {
	h.services.Close()
	h.models.Close()
}

// Profiles can share a model ID without sharing a window. Keep the registry's model intact
// so clearing the override resolves the original catalog or models.json window again.
func (h *Harness) buildModel(choice contract.ModelChoice) (*ai.Model, error) {
	model, err := coding.BuildModel(string(choice.Provider)+"/"+choice.ID, h.services)
	if err != nil || choice.ContextWindow == 0 {
		return model, err
	}
	local := *model
	local.Capabilities.ContextWindow = choice.ContextWindow
	local.PreserveContextWindow = true
	return &local, nil
}

func (h *Harness) start(ctx context.Context, c Config) error {
	model, err := h.buildModel(c.Model)
	if err != nil {
		return err
	}
	var resume string
	if !c.New {
		if resume = c.Resume; resume == "" {
			if resume, err = newest(c.SessionDir); err != nil {
				return err
			}
		}
	}
	manager, err := coding.SessionManagerFor(h.services, coding.SessionStartOptions{SessionDir: c.SessionDir, ResumePath: resume})
	if err != nil {
		return err
	}
	// A model that marks effort changes mid-conversation still gets the session's effort at the top level, where Pi sends "high"
	// (the fork's patch P8, as Dyna's Pi fork did).
	created, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services: h.services, SessionManager: manager, Model: model, ThinkingLevel: ai.ModelThinkingLevel(c.Model.Thinking),
		Tools: c.Tools, SkipBuiltinTools: c.SkipBuiltinTools, ContextUpdates: true, ActiveEffortAtTopLevel: true, ReadMaxLines: ReadMaxLines, ReadMaxBytes: ReadMaxBytes,
	})
	if err != nil {
		return err
	}
	h.session = created.Session
	if c.ReadBatch != nil {
		// The session's listener below is buffered; the agent's sees each
		// tool start before a single call can reach the MCP server.
		h.session.Agent().Subscribe(c.ReadBatch.observe)
	}
	// The Responses watchdog starts before headers, when the proxy may still
	// be waiting for an eligible account to recover.
	stream := h.session.Agent().EffectiveStreamFunction()
	h.session.Agent().SetStreamFunction(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		options.StallTimeoutMs = new(int(contract.ModelWireIdleTimeout.Milliseconds()))
		return stream(ctx, model, transcript, options)
	})
	if c.ResultTool != "" {
		h.resultTool = c.ResultTool
		previous := h.session.Agent().FinishTurnHook()
		h.session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
			for _, result := range turn.ToolResults {
				data, ok := result.Details.(json.RawMessage)
				if result.ToolName != h.resultTool || result.IsError || !ok {
					continue
				}
				h.mu.Lock()
				if h.turn != nil && h.turn.result.ToolResult == nil {
					h.turn.result.ToolResult = data
					// FinishTurn ends the agent loop before it polls steers. End the enclosing prompt too,
					// so the coding session doesn't run compaction or an extension's settle continuation.
					h.turn.finishPrompt()
				}
				h.mu.Unlock()
				return &agent.AgentTurnDecision{Action: agent.AgentTurnEnd}, nil
			}
			return previous(ctx, turn)
		})
	}
	deferUnread := !c.Workflow && c.ResultTool == ""
	if deferUnread {
		previous := h.session.Agent().FinishTurnHook()
		h.session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
			// PiG polls both queues after FinishTurn. Wait for any in-flight steer here, outside
			// the message listener, since queue changes synchronously call that listener too.
			if !h.running.Load() {
				if err := h.ClearQueue(ctx); err != nil {
					return nil, err
				}
			}
			return previous(ctx, turn)
		})
	}
	if c.TaskCompleted != nil {
		previous := h.session.Agent().FinishTurnHook()
		h.session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
			// Check after the whole batch.
			// End the prompt before a steer, compaction or final reply can
			// ask for a model that the task no longer has admission to use.
			h.mu.Lock()
			if t := h.turn; t != nil && c.TaskCompleted(t.id) {
				t.finishPrompt()
				h.mu.Unlock()
				return &agent.AgentTurnDecision{Action: agent.AgentTurnEnd}, nil
			}
			h.mu.Unlock()
			return previous(ctx, turn)
		})
	}
	h.session.SetCompactionTriggerTokens(c.CompactTokens)
	// The listener sees every event, in order, before Prompt returns. Nothing reads the buffered event channel, which
	// would otherwise fill during a long turn and hold the agent loop.
	h.session.DiscardEvents()
	h.stop = h.session.Subscribe(func(e agent.AgentEvent) {
		// PiG delivers this event synchronously before it freezes the next
		// system head, including automatic, idle and transfer compactions.
		if _, ok := e.(agent.CompactionStartEvent); ok && c.RestoreSkills != nil {
			bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			loaded, err := c.RestoreSkills(bounded)
			cancel()
			sections := slices.DeleteFunc(slices.Clone(h.sections), func(s contract.ContextSection) bool { return s.Key == contract.ContextLoadedSkills })
			// Never reuse a stale grant when the engine is unreachable. The
			// next ordinary snapshot revalidates the section as well.
			if err == nil {
				sections = append(sections, loaded...)
			}
			if applyErr := h.SetPromptSections(context.Background(), sections); applyErr != nil {
				err = applyErr
			}
			if err != nil && c.Notice != nil {
				c.Notice("Could not refresh loaded skills during compaction.")
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.turn != nil {
			h.turn.event(e)
			if deferUnread && h.turn.answered {
				h.running.Store(false)
			}
		}
	})
	var ui extension.UIContext = extension.NoopUIContext
	if c.Notice != nil {
		ui = notices{UIContext: extension.NoopUIContext, notice: c.Notice}
	}
	if err := h.session.BindExtensions(ctx, coding.ExtensionBindings{UIContext: ui}); err != nil {
		h.stop()
		return errors.Join(err, h.session.Close())
	}
	h.initialTools = slices.Clone(h.session.ActiveToolNames())
	for _, name := range c.Tools {
		if !slices.Contains(h.initialTools, name) {
			h.stop()
			return errors.Join(fmt.Errorf("the tool %s did not load", name), h.session.Close())
		}
	}
	h.mu.Lock()
	h.sessionFile = h.session.Path()
	h.mu.Unlock()
	if err := h.SetPromptSections(ctx, nil); err != nil {
		h.stop()
		return errors.Join(err, h.session.Close())
	}
	return nil
}

// notices passes on an extension's warnings and errors. The box answers no dialog.
type notices struct {
	extension.UIContext
	notice func(string)
}

func (n notices) Notify(message, kind string) {
	if kind != "info" {
		n.notice(strings.TrimSuffix(message, "\nRun /mcp to fix."))
	}
}

// newest is the session file a box continues: the one written last, or none in a new box.
func newest(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var path string
	var latest time.Time
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return "", err
		}
		if info.ModTime().After(latest) {
			path, latest = filepath.Join(dir, entry.Name()), info.ModTime()
		}
	}
	return path, nil
}

// Start sends the first input as the prompt and queues the rest as steers, which the agent reads before its first
// model request, so each is its own user message in that request. Each message names its delivery in the session file.
func (h *Harness) Start(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	if len(inputs) == 0 {
		return contract.TurnEnded{Turn: id}, errors.New("a turn needs at least one input")
	}
	return h.run(ctx, id, func(ctx context.Context) error {
		var queued error
		err := h.session.Prompt(ctx, inputs[0].Text, &coding.PromptOptions{Members: members(inputs[0]), PreflightResult: func(coding.PromptDisposition) {
			for _, input := range inputs[1:] {
				if _, err := h.session.Steer(ctx, input.Text, nil, &coding.QueueInputOptions{Members: members(input)}); err != nil {
					queued = errors.Join(queued, err)
				}
			}
			started()
		}})
		return errors.Join(err, queued)
	})
}

// Continue finishes the turn a stopped box agent left running, from what the session file holds, without sending its
// inputs again. A tool call that has no result is not run again.
func (h *Harness) Continue(ctx context.Context, id contract.TurnID, started func()) (contract.TurnEnded, error) {
	return h.run(ctx, id, func(ctx context.Context) error {
		err := h.session.ContinueRecovered(ctx, coding.ContinueOptions{Interrupted: interrupted, Started: started})
		if !errors.Is(err, coding.ErrNothingToContinue) {
			return err
		}
		// PiG omits the failed attempt from the projected transcript before
		// checking the tail. A system checkpoint
		// is not an answer and can sit after the pending input or tool result.
		for _, msg := range slices.Backward(h.session.Agent().Messages()) {
			if msg.System != nil {
				continue
			}
			if msg.Assistant != nil {
				break // an actual answer, not a pending request
			}
			_, err = h.session.RunAgentPrompt(ctx, func(ctx context.Context) ([]agent.AgentMessage, error) {
				started()
				return h.session.Agent().ContinueMessages(ctx)
			})
			return err
		}
		return err
	})
}

// interrupted is the result of a tool call that was running when the box agent stopped.
const interrupted = "interrupted: the session restarted while this call ran, so whether it finished is unknown, and it is not run again. A command it started on another machine can still be running there"

// run sends a turn and returns once the session settles. The send outlives a cancelled ctx, as a Pi process does, and
// Abort is what stops it.
func (h *Harness) run(ctx context.Context, id contract.TurnID, send func(context.Context) error) (contract.TurnEnded, error) {
	activity := func(contract.TurnID, contract.ActivityKind, string) {}
	if h.Activity != nil {
		activity = h.Activity
	}
	t := newTurn(id, activity)
	t.finished = h.Finished
	t.collectClosing = h.resultTool != ""
	sendCtx, finish := context.WithCancel(context.WithoutCancel(ctx))
	t.finishPrompt = finish
	h.mu.Lock()
	h.turn = t
	h.mu.Unlock()
	h.running.Store(true)
	sent := make(chan error, 1)
	h.sends.Go(func() {
		defer finish()
		sent <- send(sendCtx)
	})
	var err error
	select {
	case err = <-sent:
	case <-ctx.Done():
		if h.resultTool != "" {
			finish()
		}
		err = ctx.Err()
	}
	// A run that ended takes no input, however it ended. An input queued after its last look at the queue reaches no
	// request, so the end of every run drops it, a failed one too, and the runner's ClearQueue then finds nothing.
	h.queue.Lock()
	h.running.Store(false)
	h.session.ClearQueue()
	h.queue.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turn = nil
	return t.result, err
}

func (h *Harness) Steer(ctx context.Context, input contract.TurnInput) error {
	h.queue.Lock()
	defer h.queue.Unlock()
	if !h.running.Load() {
		return harness.ErrNoTurn
	}
	_, err := h.session.Steer(ctx, input.Text, nil, &coding.QueueInputOptions{Members: members(input)})
	return err
}

func (h *Harness) FollowUp(ctx context.Context, input contract.TurnInput) error {
	h.queue.Lock()
	defer h.queue.Unlock()
	if !h.running.Load() {
		return harness.ErrNoTurn
	}
	_, err := h.session.FollowUp(ctx, input.Text, nil, &coding.QueueInputOptions{Members: members(input)})
	return err
}

// ClearQueue drops the steers and follow-ups the session still holds queued. A queued input is in the session file only
// once a request read it, so what this drops was not delivered, and the engine gives it to the next turn.
func (h *Harness) ClearQueue(context.Context) error {
	h.queue.Lock()
	defer h.queue.Unlock()
	h.session.ClearQueue()
	return nil
}

// TransferModel moves the session to the model, thinking level and compaction trigger. PiG checks the conversation
// against the model and compacts it on the one that held it first when it must (coding.Session.TransferModel). Abort
// cancels that compaction, and the model stays.
func (h *Harness) TransferModel(ctx context.Context, id contract.TurnID, model contract.ModelChoice, compactTokens int, instructions string) (harness.ModelTransfer, error) {
	// The box rewrites models.json when a profile brings a model it lacked, and PiG reads the file only here and at start.
	h.services.Registry().ModelRegistry.Refresh()
	target, err := h.buildModel(model)
	// A model the box cannot use is the agent program's refusal, which fails the turn; TransferModel's own errors do not.
	if err == nil {
		err = h.session.CheckModelAuth(target)
	}
	if err != nil {
		return harness.ModelTransfer{}, fmt.Errorf("%w: %v", harness.ErrRefused, err)
	}
	if h.Activity != nil {
		if ai.ModelsAreEqual(h.session.Model(), target) {
			h.Activity(id, contract.ActivityModelWait, "waiting for model")
		} else {
			h.Activity(id, contract.ActivityModel, "changing model")
		}
		stop := h.session.Subscribe(func(e agent.AgentEvent) {
			if _, ok := e.(agent.CompactionStartEvent); ok {
				h.Activity(id, contract.ActivityCompaction, "compacting the conversation")
			}
		})
		defer stop()
	}
	result, err := h.session.TransferModel(ctx, target, coding.ModelTransferOptions{ThinkingLevel: ai.ModelThinkingLevel(model.Thinking), CompactionTriggerTokens: compactTokens})
	if err == nil && result.Path != harness.TransferAborted {
		h.modelInstructions = instructions
		err = h.SetPromptSections(ctx, h.sections)
	}
	return harness.ModelTransfer{Path: result.Path, Reason: result.Reason, TokensBefore: int64(result.TokensBefore), TokensAfter: int64(result.TokensAfter)}, err
}

// Compact summarizes the conversation when the session's own measure of its context is over the limit. The session
// knows no size right after a compaction, so a second ask does nothing.
func (h *Harness) Compact(ctx context.Context, over int64) (harness.Compaction, error) {
	usage := h.session.ContextUsage()
	if usage == nil || usage.Tokens == nil || int64(*usage.Tokens) <= over {
		return harness.Compaction{}, nil
	}
	result, err := h.session.Compact(ctx, "")
	if err != nil {
		return harness.Compaction{}, err
	}
	compaction := harness.Compaction{Compacted: true, TokensBefore: int64(result.TokensBefore), TokensAfter: int64(result.EstimatedTokensAfter)}
	if u := result.Usage; u != nil {
		compaction.Usage = contract.Usage{InputTokens: int64(u.Input), OutputTokens: int64(u.Output), CacheReadTokens: int64(u.CacheRead), CacheWriteTokens: int64(u.CacheWrite)}
	}
	return compaction, nil
}

// HostPromptSections separates the engine's unwrapped preamble from the
// ordered model, workspace and session sections that PiG tags by name.
// Both the PiG session and the ACP renderer take their inputs here.
func HostPromptSections(model string, sections []contract.ContextSection) (*string, ai.OrderedSections) {
	var preamble *string
	host := make(ai.OrderedSections, 0, len(sections)+1)
	if model != "" {
		host = append(host, ai.PromptSection{Name: "model_instructions", Value: &model})
	}
	for _, section := range sections {
		if section.Key == contract.ContextPreamble {
			preamble = &section.Text
			continue
		}
		host = append(host, ai.PromptSection{Name: string(section.Key), Value: &section.Text})
	}
	return preamble, host
}

// SetPromptSections sets the turn's context sections, after the ones PiG builds. The first request holds them in its
// system prompt, and a later change reaches the model as a context update before the next request (dyna patch P5).
func (h *Harness) SetPromptSections(_ context.Context, sections []contract.ContextSection) error {
	preamble, host := HostPromptSections(h.modelInstructions, sections)
	if preamble != nil {
		base := h.session.GetSystemPromptOptions()
		if base.CustomPrompt != *preamble {
			h.session.SetSystemPromptResources(coding.SystemPromptResources{
				CustomPrompt: *preamble, CustomPromptSet: true,
				ContextFiles: base.ContextFiles, Skills: base.Skills,
			})
		}
	}
	if err := h.session.SetHostPromptSections(host); err != nil {
		return err
	}
	h.sections = append([]contract.ContextSection(nil), sections...)
	return nil
}

// NewConversation starts a fresh PiG session file in the session directory while keeping prior files on disk.
// If the current session already has no messages (for example after box.hello opened a fresh session),
// it is left in place rather than creating a second unused file.
// It resets active tools to the session's initial set and clears cached delivery state so the next turn starts clean.
func (h *Harness) NewConversation(ctx context.Context) error {
	if len(h.session.Messages()) > 0 {
		if err := h.session.NewSession(""); err != nil {
			return err
		}
		h.mu.Lock()
		h.sessionFile = h.session.Path()
		h.mu.Unlock()
	}
	if len(h.initialTools) > 0 {
		h.session.SetActiveToolsByName(h.initialTools)
	}
	h.delivered.mu.Lock()
	h.delivered.path, h.delivered.read, h.delivered.seen = "", 0, nil
	h.delivered.mu.Unlock()
	return h.SetPromptSections(ctx, h.sections)
}

func (h *Harness) Abort(ctx context.Context) error { return h.session.Abort(ctx) }

// Summarize is PiG's tool-free summary of the whole conversation, the newest turn included, in one request that changes nothing in the
// session. It stops only when ctx ends: it is not a run, so Abort does not reach it.
func (h *Harness) Summarize(ctx context.Context, instructions string) (string, error) {
	return h.session.Summarize(ctx, instructions)
}

func (h *Harness) SessionFile() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionFile
}

// Done closes when the session closes.
func (h *Harness) Done() <-chan struct{} { return h.done }

func (h *Harness) Close() error {
	var err error
	h.closing.Do(func() {
		h.stop()
		err = h.session.Close()
		h.sends.Wait()
		h.release()
		close(h.done)
	})
	return err
}

// SetBeforeRequest holds a workflow worker at its next request boundary.
func (h *Harness) SetBeforeRequest(fn func(context.Context) error) {
	h.session.Agent().SetBeforeRequest(fn)
}
