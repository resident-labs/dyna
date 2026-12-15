package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/vibe"
)

// RunConversation serves one engine-bound generation. The supervisor supplies
// its private home, empty cwd and engine link. No box setup, local workspace
// tools or restoration from the engine's visible transcript happens here.
func RunConversation(ctx context.Context, link *http.Client) error {
	worker := conversationWorker{
		adapter: provider.Adapter(ctx), agyBinary: box.AgyBinary, vibeBinary: box.VibeBinary, accountDir: filepath.Dir(provider.VibeEnv), proxy: provider.Proxy(ctx),
		resume: provider.Resuming(ctx),
	}
	return worker.run(ctx, link)
}

// These startup settings come from the provider supervisor, not the engine
// stream, a room, or the worker's filesystem.
type conversationWorker struct {
	adapter                                  contract.Harness
	agyBinary, vibeBinary, accountDir, proxy string
	resume                                   bool
}

// A runningConversation is the resource the supervisor can park. The same
// gate covers the channel and local MCP handlers through their last call.
type runningConversation struct {
	client     *Client
	hello      contract.RuntimeHello
	runner     *Runner
	server     *conversationServer
	transcript *Transcript
	activity   *activity
	native     interface {
		boxHarness
		SessionFile() string
		CanPark() bool
	}
}

func (w conversationWorker) run(ctx context.Context, link *http.Client) error {
	if link == nil || link.Transport == nil {
		return errors.New("conversation needs a bound engine link")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := newClient(link)
	advertised := string(contract.ToolModeLegacy) + "," + string(contract.ToolModeCore)
	if w.resume {
		// Pin mode per conversation HOME: cold reopen preserves the established mode
		// (defaulting to legacy for pre-cutover HOMEs) and never flips an existing HOME.
		advertised = string(establishedToolMode(home))
	}
	hello, err := client.runtimeHello(ctx, advertised)
	if err == context.Canceled { // Retired before a harness was launched.
		return nil
	}
	if err != nil {
		return err
	}
	if w.resume {
		if want := establishedToolMode(home); want != hello.ToolMode {
			return fmt.Errorf("cannot reopen %s conversation in %s mode", want, hello.ToolMode)
		}
	} else if !hello.Agent {
		if err := saveEstablishedToolMode(home, hello.ToolMode); err != nil {
			return err
		}
	}
	client.toolMode = hello.ToolMode
	if err := ai.ConfigureHTTPDispatcher(int(contract.ModelWireIdleTimeout.Milliseconds())); err != nil {
		return err
	}
	if hello.Harness != w.adapter {
		return errors.New("conversation does not match the provider adapter")
	}
	if hello.Harness != contract.HarnessPig && w.proxy == "" {
		return errors.New("ACP runtime requires its provider outbound proxy")
	}
	go client.Run(ctx)
	if hello.Agent {
		if hello.Harness != contract.HarnessPig {
			return serveAgentTurns(ctx, client, hello, home, w.openACPAgent(client, hello, home, cwd))
		}
		return runAgentConversation(ctx, client, hello, home, cwd)
	}
	c, err := w.open(ctx, client, hello, home, cwd)
	if err != nil {
		return err
	}
	return c.serve(ctx)
}

func (w conversationWorker) open(ctx context.Context, client *Client, hello contract.RuntimeHello, home, cwd string) (_ *runningConversation, err error) {
	sessions := filepath.Join(home, "sessions")
	transcript := NewTranscript(client, sessions)
	resume, err := transcript.openConversation(ctx, hello, w.resume)
	if err != nil {
		return nil, err
	}
	runner := &Runner{}
	remote := compute.NewRemote(client.http)
	runner.Context = remote.Context
	runner.Attach = func(ctx context.Context, input contract.TurnInput) (contract.TurnInput, error) {
		return remote.Attach(ctx, runner.Turn(), input)
	}
	interrupts := dynaext.NewInterrupts()
	runner.Steered = func(sender contract.Interrupt) {
		interrupts.Send(sender)
		// Do not block stop or steer handling on a disconnected box.
		limited, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := remote.StepAside(limited, runner.Turn(), sender); err != nil {
			log.Printf("step aside: %v", err)
		}
	}
	coreMode := hello.ToolMode == contract.ToolModeCore
	mux := http.NewServeMux()
	var dyna *dynamcp.Server
	var sandbox *sandboxmcp.Server
	var discovery *toolDiscovery
	if !coreMode {
		dyna, err = remote.Dyna(hello.Discord, runner.Turn)
		if err != nil {
			return nil, err
		}
	}
	if hello.Harness != contract.HarnessPig {
		sandbox = sandboxmcp.New(remote, runner.Turn, nil)
		if coreMode && hello.Harness == contract.HarnessAgy {
			sandbox.EnableCoreTools()
		}
		mux.Handle(agySandboxPath, sandbox)
		if !coreMode {
			if hello.Harness == contract.HarnessAgy {
				discovery = newToolDiscovery(client.http, hello, sandbox, runner.Turn, contract.GitHubAgyPath)
			} else {
				// Vibe discovers tools natively. Only direct Dyna help is observable,
				// so expose no sandbox search and no remote discovery paths here.
				discovery = &toolDiscovery{turn: runner.Turn, local: map[string][]sandboxmcp.Tool{}}
			}
			for _, tool := range dyna.Tools() {
				schema, _ := json.Marshal(tool.InputSchema)
				discovery.local["dyna"] = append(discovery.local["dyna"], sandboxmcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: schema})
			}
			dyna.OnHelp = func(tool string) { discovery.note("dyna", tool) }
			mux.Handle(agyDynaPath, dyna.Agy())
		}
	} else if !coreMode {
		mux.Handle("/dyna/", dyna)
	}
	var server *conversationServer
	if hello.Harness == contract.HarnessVibe {
		if !coreMode {
			grantMCP(mux, client, hello, contract.GitHubAgyPath)
		}
		server, err = serveScoped(ctx, runner.ModelPin, mux)
	} else {
		server, err = serveConversation(ctx, client.http, runner.ModelPin, mux)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			server.Close()
		}
	}()
	notice := func(text string) {
		go func() {
			if err := client.Notice(ctx, text); err != nil {
				log.Printf("conversation notice: %v", err)
			}
		}()
	}
	activity := &activity{}
	c := &runningConversation{client: client, hello: hello, runner: runner, server: server, transcript: transcript, activity: activity}
	reporter := conversationReporter{Client: client}
	switch hello.Harness {
	case contract.HarnessPig:
		agentDir := filepath.Join(home, "pi")
		if err := os.MkdirAll(agentDir, 0700); err != nil {
			return nil, err
		}
		writeModels := func(models []contract.TextOnlyModel) error {
			cfg := server.Models(models...)
			if coreMode {
				cfg = server.CoreModels(models...)
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(agentDir, "models.json"), data, 0600)
		}
		if err := writeModels(hello.TextOnlyModels); err != nil {
			return nil, err
		}
		runner.Models = writeModels
		mcpConfigPath := filepath.Join(agentDir, "mcp.json")
		if coreMode {
			// Remove any legacy pi/mcp.json retained in a reopened HOME so PiG cannot load stale MCP servers.
			_ = os.Remove(mcpConfigPath)
		} else {
			d := pig.DynaServer(dyna.Description(), !hello.Root)
			d.URL, d.Headers = server.URL+"/dyna/", server.Headers
			servers := server.roomMCP(hello.MCP)
			servers["dyna"] = d
			if _, taken := servers["github"]; hello.GitHub && !taken {
				github := pig.GitHubServer()
				github.URL, github.Headers = server.URL+"/github/", server.Headers
				servers["github"] = github
			}
			if err := pig.WriteMCPConfig(mcpConfigPath, servers); err != nil {
				return nil, err
			}
		}
		marker := filepath.Join(home, "handoff-gen")
		// The file we just opened will be the first turn's conversation.
		// Bind supplies the text, not a second native session.
		record := handoffRecord{Gen: hello.Generation, Bound: true, Status: handoffPending}
		if resume != "" {
			record, err = adoptHandoff(contract.BoxHelloResponse{}, marker)
			if err != nil || record.Gen != hello.Generation || !record.Bound || !slices.Contains([]string{handoffPending, handoffSending, handoffAccepted, handoffCleared}, record.Status) {
				transcript.forgetConversation()
				return nil, provider.ErrStateLost
			}
		} else if err := record.save(marker); err != nil {
			return nil, err
		}
		readImage := func(ctx context.Context, path string) ([]byte, error) {
			files, err := remote.ReadFiles(ctx, runner.Turn(), []string{path})
			if err != nil {
				return nil, err
			}
			data, ok := files[path]
			if !ok {
				return nil, syscall.ENOENT
			}
			return data, nil
		}
		completed := &taskCompletedTracker{}
		pigCfg := pig.Config{
			Dir: cwd, AgentDir: agentDir, SessionDir: sessions, Model: hello.Model, CompactTokens: hello.CompactTokens,
			Instructions: hello.Instructions, ModelInstructions: hello.ModelInstructions, Notice: notice, RestoreSkills: client.restoreSkills,
			New: resume == "", Resume: resume, Bare: true, SkipBuiltinTools: true,
		}
		if coreMode {
			pigCfg.CoreTools = true
			pigCfg.Tools = slices.Clone(contract.CoreTools)
			pigCfg.TaskCompleted = completed.Completed
			pigCfg.Extensions = []extension.InlineExtension{dynaext.Workspace(dynaext.Config{
				Tools: remote, Turn: runner.Turn, ReadImage: readImage, Interrupts: interrupts, OnTaskCompleted: completed.Record,
			})}
		} else {
			pigCfg.MCPDir = agentDir
			pigCfg.TaskCompleted = func(turn contract.TurnID) bool { return dyna.TaskCompleted(turn) || completed.Completed(turn) }
			pigCfg.Extensions = []extension.InlineExtension{dynaext.Extension(dynaext.Config{
				Tools: remote, Dyna: dyna, Turn: runner.Turn, ReadImage: readImage, Interrupts: interrupts, OnTaskCompleted: completed.Record,
			})}
		}
		session, err := pig.Open(ctx, pigCfg)
		if err != nil {
			return nil, err
		}
		if w.resume && session.SessionFile() != resume {
			if err := session.Close(); err != nil {
				return nil, err
			}
			transcript.forgetConversation()
			return nil, provider.ErrStateLost
		}
		session.Activity, session.Finished = activity.set, activity.finish
		hs := &handoffStart{boxHarness: session, file: session.SessionFile, sessions: sessions, path: marker, rec: record}
		if resume != "" {
			if err := hs.observe(ctx); err != nil {
				return nil, errors.Join(err, session.Close())
			}
		}
		c.native = hs
	case contract.HarnessAgy, contract.HarnessVibe:
		servers := []acp.MCPServer{{Name: "sandbox", URL: server.URL + agySandboxPath, Headers: server.Headers}}
		if !coreMode {
			servers = append([]acp.MCPServer{{Name: "dyna", URL: server.URL + agyDynaPath, Headers: server.Headers}}, servers...)
			servers = append(servers, server.acpMCP(hello, contract.GitHubAgyPath)...)
		}
		startup, cancel := context.WithTimeout(ctx, box.SessionStartupBudget)
		defer cancel()
		if hello.Harness == contract.HarnessVibe {
			cfg := w.vibeConfig(hello, home, cwd, sessions, resume, servers)
			cfg.ReadFiles, cfg.Activity, cfg.Finished = remote.ReadFiles, activity.set, activity.finish
			cfg.RestoreSkills = client.restoreSkills
			if !coreMode && discovery != nil {
				cfg.RestoreToolHelp = discovery.help
			}
			h, err := vibe.Prepare(cfg)
			if err == nil {
				if !coreMode && discovery != nil {
					discovery.loaded = h.RecordToolHelp
				}
				sandbox.BindImageCheck(h.Vision)
				err = h.Connect(startup)
			}
			if err == vibe.ErrStateLost {
				transcript.forgetConversation()
				return nil, provider.ErrStateLost
			}
			if err != nil && (h == nil || err != vibe.ErrSetup) {
				return nil, err
			}
			session := &vibeSession{Harness: h, acpSetup: acpSetup{connect: h.Connect, refusal: err}}
			reporter.stateLost = h.StateLost
			c.native = session
			break
		}
		cfg := w.agyConfig(hello, home, cwd, sessions, resume, servers)
		cfg.CoreTools = coreMode
		if coreMode {
			cfg.GitHub = false
		}
		cfg.Notice, cfg.ReadFiles, cfg.SearchWeb = notice, remote.ReadFiles, hello.SearchWeb
		cfg.RestoreSkills = client.restoreSkills
		if !coreMode && discovery != nil {
			cfg.RestoreToolHelp = discovery.help
		}
		session, err := startAgySession(startup, cfg, activity)
		if err == agy.ErrStateLost {
			transcript.forgetConversation()
			return nil, provider.ErrStateLost
		}
		if err != nil {
			return nil, err
		}
		if !coreMode && discovery != nil {
			discovery.loaded = session.RecordToolHelp
		}
		sandbox.BindAgy(session.Harness)
		reporter.stateLost = session.StateLost
		c.native = session
	}
	if !w.resume {
		if err := transcript.bindConversation(hello, c.native.SessionFile()); err != nil {
			return nil, errors.Join(err, c.native.Close())
		}
	}
	runner.Harness = c.native
	runner.Sink = endedSink{turnReporter: reporter, transcript: transcript, files: c.files}
	return c, nil
}

func (c *runningConversation) files() []string { return []string{c.native.SessionFile()} }

func (c *runningConversation) serve(ctx context.Context) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer c.server.Close()
	defer func() {
		cancel()
		if err == context.Canceled {
			err = nil
		}
		// The supervisor accepts exact state loss only after a clean join.
		if closeErr := c.native.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		} else if refusal, ok := err.(apiError); ok && refusal.code == contract.ErrConflict && c.hello.Harness == contract.HarnessPig {
			// After a restart the engine may refuse the old workspace's
			// channel or a late receipt. PiG runs in-process and Close joined
			// its sends. Lose this generation, not the provider. A joined
			// error, failed shutdown or external ACP process has no such proof.
			err = provider.ErrStateLost
		}
		if err == provider.ErrStateLost {
			c.transcript.forgetConversation()
		}
	}()
	provider.SetIdleCheck(ctx, conversationIdle(c.hello.Harness), c.park)
	activityTicks := time.NewTicker(time.Second)
	defer activityTicks.Stop()
	go c.activity.run(ctx, activityTicks.C, c.client.TurnActivity)
	ticks := time.NewTicker(transcriptInterval)
	defer ticks.Stop()
	go c.transcript.Run(ctx, ticks.C, c.files)
	channel := make(chan error, 1)
	go func() {
		channel <- c.client.Channel(ctx, "", func(message contract.BoxMessage) error {
			c.server.gate.RLock()
			defer c.server.gate.RUnlock()
			if c.server.parked {
				return context.Canceled
			}
			if err := checkConversationMessage(c.hello, message); err != nil {
				return err
			}
			return c.runner.Handle(ctx, message)
		}, func(bool) {})
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-channel:
		return err
	case err := <-c.runner.Errors():
		return err
	case err := <-c.server.Errors:
		return err
	case <-c.native.Done():
		return errors.New("conversation harness closed")
	}
}

func (c *runningConversation) park() bool {
	if !c.server.gate.TryLock() {
		return false
	}
	defer c.server.gate.Unlock()
	c.runner.mu.Lock()
	busy := c.runner.active != "" || c.runner.compacting != nil || c.runner.answering != 0
	c.runner.mu.Unlock()
	if busy || !c.native.CanPark() {
		return false
	}
	c.client.mu.Lock()
	pending := c.client.size != 0
	c.client.mu.Unlock()
	c.server.parked = !pending && c.transcript.checkpoint(c.hello, c.native.SessionFile())
	return c.server.parked
}

func (h *handoffStart) SessionFile() string { return h.file() }

func (h *handoffStart) CanPark() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rec.settled()
}

func (r handoffRecord) settled() bool {
	return r.Bound && (r.Status == handoffAccepted || r.Status == handoffCleared)
}

const toolModeMarker = "tool-mode"

func establishedToolMode(home string) contract.ToolMode {
	data, err := os.ReadFile(filepath.Join(home, toolModeMarker))
	if err != nil {
		return contract.ToolModeLegacy
	}
	return contract.ParseToolMode(strings.TrimSpace(string(data)))
}

func saveEstablishedToolMode(home string, mode contract.ToolMode) error {
	if mode == "" {
		mode = contract.ToolModeLegacy
	}
	return os.WriteFile(filepath.Join(home, toolModeMarker), []byte(string(mode)+"\n"), 0o600)
}

func (c *Client) runtimeHello(ctx context.Context, modes ...string) (contract.RuntimeHello, error) {
	var hello contract.RuntimeHello
	var delay backoff
	advertisedModes := string(contract.ToolModeLegacy) + "," + string(contract.ToolModeCore)
	if len(modes) > 0 && modes[0] != "" {
		advertisedModes = modes[0]
	}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna"+contract.RuntimeHelloPath, nil)
		if err != nil {
			return hello, err
		}
		req.Header.Set(contract.ToolModesHeader, advertisedModes)
		// A dropped response is as retryable as a failed dial. Decode once,
		// only after a complete read; malformed grants are terminal.
		var body []byte
		var modeHeader string
		resp, err := c.http.Do(req)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				defer resp.Body.Close()
				return hello, refusal("runtime hello", resp)
			}
			modeHeader = resp.Header.Get(contract.ToolModeHeader)
			body, err = io.ReadAll(io.LimitReader(resp.Body, outgoingLimit))
			resp.Body.Close()
		}
		if err != nil {
			if !delay.wait(ctx) {
				return hello, ctx.Err()
			}
			continue
		}
		if err := json.Unmarshal(body, &hello); err != nil {
			return hello, err
		}
		hello.ToolMode = contract.ParseToolMode(modeHeader)
		if hello.Session == "" || hello.Generation == "" || hello.Model.ID == "" {
			return hello, errors.New("missing runtime conversation binding")
		}
		switch hello.Harness {
		case contract.HarnessPig:
			if hello.Model.Provider == contract.ModelProviderAnthropic || hello.Model.Provider == contract.ModelProviderOpenAI {
				return hello, nil
			}
		case contract.HarnessVibe:
			if hello.Model.Provider == contract.ModelProviderMistral {
				return hello, nil
			}
		case contract.HarnessAgy:
			if hello.Model.Provider == contract.ModelProviderGoogle {
				return hello, nil
			}
		}
		return hello, fmt.Errorf("unsupported runtime harness %q for %q", hello.Harness, hello.Model.Provider)
	}
}

func checkConversationMessage(hello contract.RuntimeHello, message contract.BoxMessage) error {
	switch m := message.Body.(type) {
	case contract.TurnStart:
		if m.Turn == "" || m.Conversation == nil || m.Conversation.Generation != hello.Generation || m.Model.Provider != hello.Model.Provider || m.Model.ID != hello.Model.ID {
			return errors.New("turn does not belong to this conversation")
		}
	case contract.HandoffAsk:
		if m.Generation != hello.Generation || m.Request == "" {
			return errors.New("handoff does not belong to this conversation")
		}
	case contract.TurnSteer, contract.TurnStop:
	default:
		return errors.New("unsupported conversation message")
	}
	return nil
}

type conversationReporter struct {
	*Client
	stateLost func() bool
}

func (c conversationReporter) TurnOutput(ctx context.Context, result contract.TurnEnded) error {
	// Delivery receipts and the transcript have gone first. On native loss,
	// the engine must settle the turn and retire its generation in one commit.
	// An ordinary failed output would leave the interrupted session reusable.
	if c.stateLost != nil && c.stateLost() {
		return provider.ErrStateLost
	}
	// The engine reads the pin from body.turn. Only this report waits for
	// compute to come back so the engine can snapshot its jobs.
	var delay backoff
	for {
		err := c.Client.TurnOutput(ctx, result)
		var problem apiError
		if !errors.As(err, &problem) || problem.code != contract.ErrUnavailable {
			return err
		}
		if !delay.wait(ctx) {
			return ctx.Err()
		}
	}
}

// acpMCP uses exactly the room grant and private headers used for PiG. A
// room server named github takes precedence over the engine's GitHub route.
func (s *conversationServer) acpMCP(hello contract.RuntimeHello, githubPath string) []acp.MCPServer {
	room := s.roomMCP(hello.MCP)
	servers := make([]acp.MCPServer, 0, len(room)+1)
	for _, name := range hello.MCP {
		grant := room[name]
		servers = append(servers, acp.MCPServer{Name: name, URL: grant.URL, Headers: grant.Headers})
	}
	if _, taken := room["github"]; hello.GitHub && !taken {
		servers = append(servers, acp.MCPServer{Name: "github", URL: s.URL + githubPath, Headers: s.Headers})
	}
	return servers
}

func (w conversationWorker) agyConfig(hello contract.RuntimeHello, home, cwd, sessions, resume string, servers []acp.MCPServer) agy.Config {
	cfg := agy.Config{
		Binary: w.agyBinary, Proxy: w.proxy, GeminiDir: filepath.Join(home, "agy"), AccountDir: w.accountDir, Dir: cwd, SessionDir: sessions,
		Model: hello.Model, Instructions: hello.Instructions, ModelInstructions: hello.ModelInstructions, MCPServers: servers, New: resume == "",
		GitHub: hello.GitHub,
	}
	if resume != "" {
		cfg.Resume, cfg.HandoffGen = resume, hello.Generation
	}
	return cfg
}

type vibeSession struct {
	*vibe.Harness
	acpSetup
}

func (w conversationWorker) vibeConfig(hello contract.RuntimeHello, home, cwd, sessions, resume string, servers []acp.MCPServer) vibe.Config {
	return vibe.Config{Binary: w.vibeBinary, Proxy: w.proxy, Home: home, Dir: cwd, SessionDir: sessions, Resume: resume, Generation: hello.Generation,
		EnvFile: filepath.Join(w.accountDir, filepath.Base(provider.VibeEnv)), AuthFile: filepath.Join(w.accountDir, filepath.Base(provider.VibeAuth)),
		Model: hello.Model, Instructions: hello.Instructions, ModelInstructions: hello.ModelInstructions, MCPServers: servers}
}
