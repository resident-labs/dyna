// Package pig runs a session of PiG, the Go port of Pi, inside the box agent's own process.
package pig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/builtin/codemode"
	"github.com/MichaelKinsy/PiG/coding/extension/builtin/toolsearch"
	"github.com/MichaelKinsy/PiG/coding/mcpext"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// Config is what a session runs with. AgentDir holds models.json, settings.json, mcp.json, the skills folder and the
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
	// Extensions load ahead of the built-in codemode, tool_search and MCP ones and of the packages' extensions, so a
	// tool of theirs takes the place of a built-in, MCP or package tool of its name.
	Extensions []extension.InlineExtension
	// Notice hears the warnings an extension gives outside a turn, such as an MCP server that did not connect, and each
	// package extension that failed to load, which leaves the session running without it.
	Notice func(string)
	// Tools is the exact list of tools the session has, and no others, in a resumed conversation too. Empty keeps the
	// box's usual set. Bare loads no ambient extensions, skills, instructions or prompts.
	// A bare provider session with the usual (not fixed) tools still gets codemode.
	Tools []string
	// ToolModifiers are "+name"/"-name" tool modifiers applied after replaying a resumed transcript when Tools is empty.
	// Keeping Tools empty preserves bare provider codemode loading while allowing legacy rollbacks to re-enable required tools.
	ToolModifiers []string
	Bare          bool
	// SkipBuiltinTools removes PiG’s native workspace tools from the registry.
	// Provider workers accept only tools registered by their remote extensions.
	SkipBuiltinTools bool
	// CoreTools strips obsolete non-core tool declarations (such as historical tool_addition
	// entries for MCP/tool_search/codemode) from outgoing model requests when reopening legacy transcripts.
	CoreTools bool
	// MCPDir is a folder whose mcp.json a Bare session loads its MCP servers from, beside tool_search for their deferred tools;
	// the session's Tools must name tool_search. Empty loads none.
	MCPDir string
	// ResultTool is a workflow step's return tool. On success its JSON details end the turn and become the result.
	// Workers with a result tool also retain the individual closing messages for a text fallback.
	ResultTool *extension.ToolDefinition
	// TaskCompleted checks whether this turn's task lead ended its own goal.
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
	coreTools         bool

	mu          sync.Mutex
	turn        *turn // the turn running now, nil between turns
	sessionFile string

	delivered deliveries

	// queue orders inputs against the end of a run: Steer and FollowUp queue only while running, and the run's end clears
	// the queue. It is not mu, which the session's listener takes while a steer emits its queue update.
	queue   sync.Mutex
	running bool
}

var _ harness.Harness = (*Harness)(nil)

// CodemodeOutputTokens is the default budget for model-facing script output.
const CodemodeOutputTokens = 3000

// ReadMaxLines and ReadMaxBytes cap what one read returns, here and in the box's tool executor.
const (
	ReadMaxLines = 1000
	ReadMaxBytes = 25 << 10
)

// Open starts the session, continuing the newest one in the session folder if there is one.
func Open(ctx context.Context, c Config) (*Harness, error) {
	extensions := append([]extension.InlineExtension{}, c.Extensions...)
	if c.ResultTool != nil {
		extensions = append(extensions, extension.NamedInlineExtension{Name: "workflow-result", Factory: func(api extension.API) error {
			api.RegisterTool(*c.ResultTool)
			return nil
		}})
	}
	// Main conversations keep codemode even without native workspace tools.
	// Agents that name a fixed tool set do not get a script runner.
	if !c.Bare || (c.SkipBuiltinTools && len(c.Tools) == 0) {
		extensions = append(extensions, extension.NamedInlineExtension{Name: "codemode", Replaceable: true, Factory: codemode.CreateCodemodeExtension(codemode.Options{DefaultMaxOutputTokens: CodemodeOutputTokens})})
	}
	if !c.Bare || c.MCPDir != "" {
		opts := mcpext.Options{AgentDir: c.AgentDir, ConfigDirName: ".pi", DeferredToolsSection: true}
		if c.Bare {
			opts.LoadConfig = func(context.Context) mcpext.LoadedMcpConfig {
				return mcpext.LoadMcpConfig(mcpext.LoadOptions{AgentDir: c.MCPDir})
			}
		}
		extensions = append(extensions,
			extension.NamedInlineExtension{Name: "tool-search", Replaceable: true, Factory: toolsearch.CreateToolSearchExtensionWith(toolsearch.Options{DeferredToolsSection: true, DefaultLimit: 3})},
			extension.NamedInlineExtension{Name: "mcp", Replaceable: true, Factory: mcpext.CreateMcpExtension(opts)},
		)
	}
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
			ExtensionFactories: extensions,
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
	h := &Harness{services: services, models: models, done: make(chan struct{}), modelInstructions: c.ModelInstructions, coreTools: c.CoreTools}
	if err := h.start(ctx, c); err != nil {
		h.release()
		return nil, err
	}
	return h, nil
}

// release closes the services, and the model runtime that was made for them.
func (h *Harness) release() {
	h.services.Close()
	h.models.Close()
}

func (h *Harness) start(ctx context.Context, c Config) error {
	model, err := coding.BuildModel(string(c.Model.Provider)+"/"+c.Model.ID, h.services)
	if err != nil {
		return err
	}
	if c.CoreTools {
		model = coreModeModel(model, h.services)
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
	// "+bash" keeps the extension's bash active in a resumed session, which restores the tools its transcript recorded.
	// A model that marks effort changes mid-conversation still gets the session's effort at the top level, where Pi sends "high"
	// (the fork's patch P8, as Dyna's Pi fork did).
	tools := []string{"+codemode", "+bash"}
	if len(c.Tools) > 0 {
		tools = c.Tools
	} else if len(c.ToolModifiers) > 0 {
		tools = c.ToolModifiers
	}
	created, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services: h.services, SessionManager: manager, Model: model, ThinkingLevel: ai.ModelThinkingLevel(c.Model.Thinking),
		Tools: tools, SkipBuiltinTools: c.SkipBuiltinTools, ContextUpdates: true, ActiveEffortAtTopLevel: true, ReadMaxLines: ReadMaxLines, ReadMaxBytes: ReadMaxBytes,
	})
	if err != nil {
		return err
	}
	h.session = created.Session
	// The Responses watchdog starts before headers, when the proxy may still
	// be waiting for an eligible account to recover.
	stream := h.session.Agent().EffectiveStreamFunction()
	h.session.Agent().SetStreamFunction(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		options.StallTimeoutMs = new(int(contract.ModelWireIdleTimeout.Milliseconds()))
		if c.CoreTools {
			model = coreModeModel(model, h.services)
			transcript = filterTranscriptToActiveTools(transcript, h.session.ActiveToolNames(), h.session.GetSystemPromptOptions().CustomPrompt)
		}
		return stream(ctx, model, transcript, options)
	})
	if c.ResultTool != nil {
		h.resultTool = c.ResultTool.Name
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
	if c.TaskCompleted != nil {
		previous := h.session.Agent().FinishTurnHook()
		h.session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
			// Check after the whole batch, including calls inside codemode.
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

// coreModeModel returns a shallow copy of model with only SupportsMidConvoToolChanges disabled
// (rebuilding its Anthropic provider with that compat copy) so Anthropic requests in core-tools-only
// mode omit __pi_deferred_placeholder__ while preserving all other compat flags, legacy sessions,
// and shared catalog entries.
func coreModeModel(model *ai.Model, svcs *coding.AgentSessionServices) *ai.Model {
	if model == nil {
		return nil
	}
	if model.ProviderMeta.API != ai.APIAnthropicMessages ||
		model.ProviderMeta.Compat == nil ||
		model.ProviderMeta.Compat.SupportsMidConvoToolChanges == nil ||
		!*model.ProviderMeta.Compat.SupportsMidConvoToolChanges {
		return model
	}
	cp := *model
	compat := *model.ProviderMeta.Compat
	f := false
	compat.SupportsMidConvoToolChanges = &f
	cp.ProviderMeta.Compat = &compat

	meta := cp
	meta.Provider = nil
	providerID := cp.ProviderMeta.ProviderID
	if providerID == "" {
		providerID = "anthropic"
	}
	cfg := ai.AnthropicConfig{
		ModelMetadata: &meta,
		BaseURL:       cp.ProviderMeta.BaseURL,
		Model:         cp.ID,
		ProviderID:    providerID,
		ExtraHeaders:  maps.Clone(cp.ProviderMeta.Headers),
		Compat:        &compat,
	}
	if svcs != nil {
		cfg.GetAPIKey = func(ctx context.Context) (string, error) {
			auth, err := svcs.ModelRuntime().GetModelAuth(ctx, model)
			if err != nil {
				return "", err
			}
			return auth.Auth.APIKey, nil
		}
	}
	cp.Provider = ai.WrapBuiltinProvider(providerID, ai.NewAnthropicProvider(cfg))
	return &cp
}

const (
	pigPreambleSection      = "preamble"
	pigDeferredToolsSection = "deferred_tools"
	pigContextUpdatePrefix  = "[Context update]\n"
	pigContextUpdateSuffix  = "\n[/Context update]"
)

func userMessageText(u ai.UserMessage) (string, bool) {
	switch c := u.Content.(type) {
	case ai.UserText:
		return string(c), true
	case ai.UserContentBlocks:
		if len(c) == 1 {
			if tc, ok := c[0].(ai.TextContent); ok {
				return tc.Text, true
			}
		}
	}
	return "", false
}

func isStaleContextUpdateBlock(block string) bool {
	for _, prefix := range []string{
		"Changed section " + pigPreambleSection + ":",
		"New section " + pigPreambleSection + ":",
		"Removed section " + pigPreambleSection + ".",
		"Changed section " + pigDeferredToolsSection + ":",
		"New section " + pigDeferredToolsSection + ":",
		"Removed section " + pigDeferredToolsSection + ".",
	} {
		if strings.HasPrefix(block, prefix) {
			return true
		}
	}
	return false
}

// sanitizeContextUpdateText strips stale preamble and deferred_tools update blocks
// from a PiG [Context update] message. It returns (updated, keep, changed).
func sanitizeContextUpdateText(text string) (string, bool, bool) {
	if !strings.HasPrefix(text, pigContextUpdatePrefix) || !strings.HasSuffix(text, pigContextUpdateSuffix) {
		return text, true, false
	}
	body := text[len(pigContextUpdatePrefix) : len(text)-len(pigContextUpdateSuffix)]
	blocks := strings.Split(body, "\n\n")
	changed := false
	kept := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if isStaleContextUpdateBlock(block) {
			changed = true
			continue
		}
		kept = append(kept, block)
	}
	if !changed {
		return text, true, false
	}
	if len(kept) == 0 {
		return "", false, true
	}
	return pigContextUpdatePrefix + strings.Join(kept, "\n\n") + pigContextUpdateSuffix, true, true
}

func systemNeedsCoreFilter(sys ai.SystemMessage, allowed map[string]bool, currentPreamble string) bool {
	for _, t := range sys.ToolsAdded {
		if !allowed[t.Name] {
			return true
		}
	}
	for _, t := range sys.ToolsRemoved {
		if !allowed[t.Name] {
			return true
		}
	}
	for _, sec := range sys.Sections {
		if sec.Name == pigDeferredToolsSection {
			return true
		}
		if sec.Name == pigPreambleSection && currentPreamble != "" && (sec.Value == nil || *sec.Value != currentPreamble) {
			return true
		}
	}
	if len(sys.Sections) == 0 && currentPreamble != "" {
		if text, ok := sys.Content.(ai.SystemText); ok && string(text) != "" && string(text) != currentPreamble {
			return true
		}
	}
	return false
}

// filterTranscriptToActiveTools removes obsolete tool schemas, deferred_tools catalogs, and stale
// legacy active instructions from the outgoing model view in core-tools-only mode, without mutating
// the shared transcript or deep-copying when nothing needs filtering.
func filterTranscriptToActiveTools(transcript ai.TranscriptContext, active []string, currentPreamble string) ai.TranscriptContext {
	allowed := make(map[string]bool, len(active))
	for _, name := range active {
		allowed[name] = true
	}
	needsFilter := false
	for i := 0; i < transcript.Len(); i++ {
		switch msg := transcript.At(i).(type) {
		case ai.SystemMessage:
			if systemNeedsCoreFilter(msg, allowed, currentPreamble) {
				needsFilter = true
			}
		case ai.UserMessage:
			if text, ok := userMessageText(msg); ok {
				if _, _, changed := sanitizeContextUpdateText(text); changed {
					needsFilter = true
				}
			}
		}
		if needsFilter {
			break
		}
	}
	if !needsFilter {
		return transcript
	}
	msgs := transcript.Messages()
	out := make([]ai.Message, 0, len(msgs))
	for _, msg := range msgs {
		switch m := msg.(type) {
		case ai.SystemMessage:
			if len(m.ToolsAdded) > 0 {
				kept := make([]ai.ToolSchema, 0, len(m.ToolsAdded))
				for _, t := range m.ToolsAdded {
					if allowed[t.Name] {
						kept = append(kept, t)
					}
				}
				m.ToolsAdded = kept
			}
			if len(m.ToolsRemoved) > 0 {
				kept := make([]ai.ToolReference, 0, len(m.ToolsRemoved))
				for _, t := range m.ToolsRemoved {
					if allowed[t.Name] {
						kept = append(kept, t)
					}
				}
				m.ToolsRemoved = kept
			}
			if len(m.Sections) > 0 {
				kept := make(ai.OrderedSections, 0, len(m.Sections))
				for _, sec := range m.Sections {
					if sec.Name == pigDeferredToolsSection {
						continue
					}
					if sec.Name == pigPreambleSection && currentPreamble != "" {
						p := currentPreamble
						sec.Value = &p
					}
					kept = append(kept, sec)
				}
				m.Sections = kept
			} else if currentPreamble != "" {
				if text, ok := m.Content.(ai.SystemText); ok && string(text) != "" && string(text) != currentPreamble {
					m.Content = ai.SystemText(currentPreamble)
				}
			}
			out = append(out, m)
		case ai.UserMessage:
			if text, ok := userMessageText(m); ok {
				updated, keep, changed := sanitizeContextUpdateText(text)
				if changed {
					if !keep {
						continue
					}
					switch m.Content.(type) {
					case ai.UserText:
						m.Content = ai.UserText(updated)
					case ai.UserContentBlocks:
						m.Content = ai.UserContentBlocks{ai.TextContent{Text: updated}}
					}
				}
			}
			out = append(out, m)
		default:
			out = append(out, msg)
		}
	}
	return ai.NormalizeContext(ai.Context{Messages: out})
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
		// checking the tail. A system checkpoint (for instance from tool_search)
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
	h.queue.Lock()
	h.running = true
	h.queue.Unlock()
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
	h.running = false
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
	if !h.running {
		return harness.ErrNoTurn
	}
	_, err := h.session.Steer(ctx, input.Text, nil, &coding.QueueInputOptions{Members: members(input)})
	return err
}

func (h *Harness) FollowUp(ctx context.Context, input contract.TurnInput) error {
	h.queue.Lock()
	defer h.queue.Unlock()
	if !h.running {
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
	target, err := coding.BuildModel(string(model.Provider)+"/"+model.ID, h.services)
	if err == nil && h.coreTools {
		target = coreModeModel(target, h.services)
	}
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

// SetPromptSections sets the turn's context sections, after the ones PiG builds. The first request holds them in its
// system prompt, and a later change reaches the model as a context update before the next request (dyna patch P5).
func (h *Harness) SetPromptSections(_ context.Context, sections []contract.ContextSection) error {
	host := make(ai.OrderedSections, 0, len(sections)+1)
	if h.modelInstructions != "" {
		host = append(host, ai.PromptSection{Name: "model_instructions", Value: &h.modelInstructions})
	}
	for _, section := range sections {
		if section.Key == contract.ContextPreamble {
			// PiG reserves preamble for the unwrapped head. Update its source,
			// not the transcript: P5 diffs against what the model already holds.
			base := h.session.GetSystemPromptOptions()
			if base.CustomPrompt != section.Text {
				h.session.SetSystemPromptResources(coding.SystemPromptResources{
					CustomPrompt: section.Text, CustomPromptSet: true,
					ContextFiles: base.ContextFiles, Skills: base.Skills,
				})
			}
			continue
		}
		host = append(host, ai.PromptSection{Name: string(section.Key), Value: &section.Text})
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
