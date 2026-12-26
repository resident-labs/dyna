//go:build linux

package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/computer"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	engineSocket   = "/run/dyna/engine/engine.sock"
	computerSocket = "/run/dyna/agent.sock"
)

// boxHarness is what runs a box's turns: the session's Pi.
type boxHarness interface {
	harness.Harness
	Done() <-chan struct{}
}

// Run starts the desktop service and the workspace shared by local and hosted harnesses.
func Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := NewClient(engineSocket)
	ghDir, err := client.GHSocket(ctx, "/run/dyna", contract.GHPath)
	if err != nil {
		return fmt.Errorf("start gh socket: %w", err)
	}
	if err := os.Setenv("GH_CONFIG_DIR", ghDir); err != nil {
		return err
	}
	errs := make(chan error, 4)
	states := make(chan struct{}, 1)
	var computerRunning atomic.Bool
	desktop, closeComputer, err := computer.Serve(ctx, computerSocket, errs, func(running bool) {
		computerRunning.Store(running)
		select {
		case states <- struct{}{}:
		default:
		}
	}, client)
	if err != nil {
		return err
	}
	defer closeComputer()
	go client.Run(ctx)
	go func() {
		for {
			select {
			case <-states:
				running := computerRunning.Load()
				state := contract.ComputerStopped
				if running {
					state = contract.ComputerRunning
				}
				body, _ := json.Marshal(contract.ComputerChangedRequest{To: state})
				_, _ = client.call(ctx, contract.MethodComputerChanged, body)
			case <-ctx.Done():
				return
			}
		}
	}()
	listener, err := net.Listen("tcp", "127.0.0.1:7781")
	if err != nil {
		return err
	}
	defer listener.Close()
	return boxStart{WorkspaceLayout: box.WorkspaceLayout{Home: "/box", RunDir: "/run/dyna"}, listener: listener, stopComputer: desktop.Stop, states: states, errs: errs}.serve(ctx, client)
}

// boxStart holds the box's mounts, loopback listener and desktop service.
type boxStart struct {
	box.WorkspaceLayout
	listener     net.Listener
	stopComputer func() error
	states       chan<- struct{}
	errs         chan error
}

func (b boxStart) serve(ctx context.Context, client *Client) (err error) {
	steps := box.NewStepLog("box agent")
	workspace := rand.Text()
	hello, err := client.Hello(ctx, workspace)
	if err != nil {
		return err
	}
	steps.Done("hello")
	// A hosted turn has no local Runner to retry checkout or report setup failure.
	starting := true
	if hello.ComputeOnly {
		defer func() {
			if starting && err != nil && ctx.Err() == nil {
				report, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if failed := client.Notice(report, "Compute setup failed: "+err.Error()); failed != nil {
					log.Printf("compute setup notice: %v", failed)
				}
			}
		}()
	}
	piDir := b.AgentDir()
	work := b.Work()
	workdir := work
	if len(hello.Repos) > 0 {
		workdir = filepath.Join(workdir, string(hello.Repos[0].Name))
	}
	// The prompt sends builds and tests to scratch.
	for _, dir := range []string{workdir, filepath.Join(b.Home, "scratch")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	setup := func(ctx context.Context) error {
		return setupRepos(ctx, work, filepath.Join(b.Home, "state/setup"), hello.Repos, hello.GitName, hello.GitEmail, hello.GitSigningKey, runGit)
	}
	if err := setup(ctx); err != nil && hello.ComputeOnly {
		return fmt.Errorf("repository setup: %w", err)
	}
	steps.Done("repository setup")
	for _, link := range b.InstructionLinks() {
		if err := os.MkdirAll(filepath.Dir(link.Path), 0700); err != nil {
			return err
		}
		if err := os.Remove(link.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(link.Target, link.Path); err != nil {
			return err
		}
	}
	// Retire only the exact symlink left in an older workspace.
	link := filepath.Join(b.Home, "mcp")
	if target, err := os.Readlink(link); err == nil && target == filepath.Join(b.RunDir, "mcpfs", "tree") {
		_ = os.Remove(link)
	}
	roomMCP, problems, err := roomAddons(hello.Root, b.WorkspaceLayout).apply(ctx)
	if err != nil {
		return err
	}
	steps.Done("add-ons")
	notice := func(text string) {
		if err := client.Notice(ctx, text); err != nil {
			log.Printf("notice: %v", err)
		}
	}
	if text := addonNotice(problems); text != "" {
		notice(text)
	}
	jobs := shell.New(shell.Config{After: time.After, Report: func(r contract.ShellJobEndedRequest) error { return client.ShellJobEnded(ctx, r) }, Running: func(r contract.ShellJobRunningRequest) error { return client.ShellJobRunning(ctx, r) }, Host: client.HostRun, HostStop: client.HostStop, Keep: filepath.Join(b.Home, "state/jobs")})
	defer jobs.Close()
	client.shellJobs = jobs.Running
	jobs.RestoreHostJobs(hello.HostJobs)
	if err := jobs.RestoreFinished(); err != nil {
		log.Printf("finished jobs from before the restart: %v", err)
	}
	// Every harness runs read, write, edit, bash and job through the executor. The session's calls belong to the runner's turn.
	tools := compute.New(jobs)
	completed := &taskCompletedTracker{}
	tools.SessionShell = client.sessionShell(filepath.Join(b.RunDir, "calls"), completed.Record)
	// A workflow agent's commands take turns at builds through the build lock's shims, and post through their own socket.
	shims := filepath.Join(piDir, "build-lock")
	builds, err := newBuildLock(shims, buildLockHold)
	if err != nil {
		return err
	}
	defer builds.listener.Close()
	tools.AgentShell = func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentShell(ctx, id, filepath.Join(b.RunDir, "runs"), shims)
	}
	tools.Script = (&codemodeTool{files: tools.Bind, jobs: jobs, socket: tools.SessionShell, agentShell: tools.AgentShell, agentSocket: func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentSocket(ctx, filepath.Join(b.RunDir, "runs"), id)
	}, computer: computer.NewAgent(computerSocket), storePath: filepath.Join(b.Home, "state/script-store.json")}).Call
	// A workflow agent's post goes to its parent, with each path read from its folder.
	agentPost := func(ctx context.Context, id contract.AgentID, dir, text string, paths []string) error {
		req := contract.AgentPostRequest{ID: id, Text: text}
		for _, path := range paths {
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			attachment, err := post.UploadHTTP(ctx, client.http, "", path)
			if err != nil {
				return err
			}
			req.Attachments = append(req.Attachments, attachment)
		}
		return client.AgentPost(ctx, req)
	}
	computeCalls := &compute.Server{Executor: tools, Workspace: workspace, Dir: workdir, AgentDir: piDir, Attach: client.Attach, Post: agentPost, Answer: client.ComputeAnswer, MCP: roomMCP}
	defer computeCalls.CloseMCP()
	mcpCat := newMCPCatalog(ctx, computeCalls, b.AddonBundles(hello.Root))
	computeCalls.RoomTools = mcpCat.roomToolNames
	mcpCat.notice = func(text string) { go notice(text) }
	defer mcpCat.Close()
	wireBoxMCPHandlers(client, ctx, workspace, computeCalls, mcpCat)
	client.computeReady = func() error {
		return verifyComputeCoreCLIs(ctx)
	}
	mcpCat.Apply(roomMCP)

	mux := http.NewServeMux()
	// The checkout's git remote and sccache use these routes in both modes.
	mux.Handle("/build-cache/", http.StripPrefix("/build-cache", BuildCacheRoute(filepath.Join(b.RunDir, "build-cache/cache.sock"))))
	server := &http.Server{Handler: mux}
	defer server.Close()
	agentConfig := AgentsConfig{Workspace: workspace, Engine: client, Slots: hello.AgentSlots}
	var runner *Runner
	var runnerErrs <-chan error
	var done <-chan struct{}
	var h boxHarness
	var files func() []string
	var transcript *Transcript
	if hello.ComputeOnly {
		mux.Handle("/git/", gitRoute(filepath.Join(b.RunDir, "engine/engine.sock")))
	} else {
		if err := ai.ConfigureHTTPDispatcher(int(contract.ModelWireIdleTimeout.Milliseconds())); err != nil {
			return err
		}
		mux.Handle("/shell/", http.StripPrefix("/shell", jobs.Handler()))
		mux.Handle("/", ModelRoute(engineSocket))

		runner = &Runner{Codemode: hello.Codemode}
		if hello.Codemode {
			hello.Instructions = contract.ExecPrompt(hello.Instructions)
		}
	}
	go func() { b.errs <- server.Serve(b.listener) }()
	if runner != nil {
		turn := runner.Turn
		var readGitHub *http.Client
		if _, taken := roomMCP["github"]; hello.GitHub && !taken {
			readGitHub = client.http
		}
		sessions := filepath.Join(piDir, "sessions")
		if err = os.MkdirAll(sessions, 0700); err != nil {
			return err
		}
		if err := restoreTranscripts(ctx, sessions, hello.Transcripts, client.TranscriptFetch); err != nil {
			var rejected apiError
			if !errors.As(err, &rejected) || rejected.code != contract.ErrConflict {
				return err
			}
			log.Printf("transcript restore: %v", err)
		}
		modelsPath := filepath.Join(piDir, "models.json")
		writeModels := func(textOnly []contract.TextOnlyModel) error {
			models, err := json.Marshal(Models(textOnly...))
			if err != nil {
				return err
			}
			return os.WriteFile(modelsPath, models, 0600)
		}
		if err = writeModels(hello.TextOnlyModels); err != nil {
			return err
		}
		activity := &activity{}
		transcript = NewTranscript(client, sessions)
		rec, err := adoptHandoff(hello, handoffMarker)
		if err != nil {
			return err
		}
		open, next, err := planOpen(rec, sessions, hello.Fresh)
		if err != nil {
			return err
		}

		agentTools := sessionTools(tools.Bind(contract.ToolScope{Dir: workdir}), client, hello.Codemode)
		reads := retryMissingReads(agentTools)
		toolServer, err := servePigTools(ctx, agentTools, turn)
		if err != nil {
			return err
		}
		defer toolServer.Close()
		session, err := pig.Open(ctx, pig.Config{
			Dir:               workdir,
			AgentDir:          piDir,
			SessionDir:        sessions,
			Model:             hello.Model,
			CompactTokens:     hello.CompactTokens,
			Instructions:      hello.Instructions,
			ModelInstructions: hello.ModelInstructions,
			New:               open.New,
			Resume:            open.Resume,
			Tools:             compute.Names(agentTools),
			SkipBuiltinTools:  true,
			TaskCompleted:     completed.Completed,
			ReadBatch:         reads,
			Extensions:        []extension.InlineExtension{dynaext.Images(nil)},
			Servers:           []acp.MCPServer{sandboxServer(toolServer)},
			Notice:            func(text string) { go notice(text) },
		})
		if err != nil {
			return err
		}
		session.Activity = activity.set
		session.Finished = activity.finish
		piHarness := &handoffStart{boxHarness: session, file: session.SessionFile, sessions: sessions, path: handoffMarker, rec: rec}
		if next != rec {
			if err := piHarness.move(next); err != nil {
				return err
			}
		}
		if err := piHarness.attach(ctx); err != nil {
			return err
		}
		h, files = piHarness, func() []string { return []string{session.SessionFile()} }
		defer h.Close()
		agentConfig.Sessions, agentConfig.Transcript = sessions, transcript
		agentConfig.Open = func(ctx context.Context, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
			models := WorkerModels(turn.Key(), hello.TextOnlyModels...)
			var shell string
			if slices.Contains(turn.Tools, "bash") {
				var err error
				if shell, err = tools.AgentShell(ctx, turn.ID); err != nil {
					return nil, err
				}
			}
			box := agentBox{Shell: shell, AgentDir: piDir, Workdir: workdir, Core: hello.WorkerInstructions, Notice: func(text string) { go notice(text) }, GitHub: readGitHub}
			box.Workspace = tools.Bind(contract.ToolScope{Dir: cmp.Or(turn.Dir, workdir), Worker: true, Tools: turn.Tools, Agent: turn.ID})
			box.Post = func(ctx context.Context, id contract.AgentID, text string, paths []string) error {
				return agentPost(ctx, id, cmp.Or(turn.Dir, workdir), text, paths)
			}
			return openAgent(ctx, box, models, turn, dir, schema, toolCall)
		}
		activityTicks := time.NewTicker(time.Second)
		defer activityTicks.Stop()
		go activity.run(ctx, activityTicks.C, client.TurnActivity)
		runner.Harness, runner.Setup, runner.Attach, runner.Steered = h, setup, client.Attach, jobs.StepAside
		runner.Models = writeModels
		runnerErrs, done = runner.Errors(), h.Done()
	}
	agents := NewAgents(ctx, agentConfig)
	upload := func(ctx context.Context, path string) (contract.Attachment, error) {
		return post.UploadHTTP(ctx, client.http, "", path)
	}
	workflows := NewWorkflows(WorkflowsConfig{Engine: client, Agents: agents, Workdir: workdir, Trees: filepath.Join(work, ".runs"), Upload: upload, Builds: builds, Slots: hello.AgentSlots})
	if len(hello.Repos) > 0 {
		workflows.config.Branch = hello.Repos[0].Branch
	}
	if h != nil {
		sessionFiles := files
		files = func() []string { return append(sessionFiles(), agents.Files()...) }
		runner.Sink = endedSink{turnReporter: client, transcript: transcript, files: files}
		transcript.syncLogged(ctx, files()...)
		ticks := time.NewTicker(transcriptInterval)
		defer ticks.Stop()
		go transcript.Run(ctx, ticks.C, files)
	}
	steps.Done("session start")
	starting = false
	var closing atomic.Bool
	var stopShellWatch context.CancelFunc
	var shellDone chan struct{}
	stats := newBoxStats()
	stopShell := func() {
		if stopShellWatch != nil {
			stopShellWatch()
			<-shellDone
			stopShellWatch = nil
		}
	}
	binary, err := runningSum()
	if err != nil {
		log.Printf("binary checksum: %v", err)
	}
	var channels atomic.Int32
	go func() {
		b.errs <- client.Channel(ctx, binary, func(message contract.BoxMessage) error {
			switch body := message.Body.(type) {
			case contract.ShellWatchStart:
				stopShell()
				var watch context.Context
				watch, stopShellWatch = context.WithCancel(ctx)
				shellDone = make(chan struct{})
				go func() {
					defer close(shellDone)
					client.watchShell(watch, jobs, body.Generation, time.NewTicker(250*time.Millisecond))
				}()
				return nil
			case contract.ShellWatchStop:
				stopShell()
				return nil
			case contract.BoxStatsAsk:
				// A first reading takes a moment, and the channel keeps reading meanwhile.
				go client.reportStats(ctx, stats, body.Ask)
				return nil
			case contract.ComputeCall:
				computeCalls.Handle(ctx, body)
				return nil
			case contract.MCPRefresh:
				go func() {
					if err := mcpCat.Refresh(); err != nil && ctx.Err() == nil {
						log.Printf("MCP refresh: %v", err)
					}
				}()
				return nil
			case contract.AgentReady:
				agents.RemoteReady(body.ID)
				return nil
			case contract.AgentStop:
				agents.Stop(body.ID)
				return nil
			case contract.Workflow2Start:
				workflows.Start(ctx, body.Run)
				return nil
			case contract.Workflow2Steer:
				go workflows.Steer(ctx, body)
				return nil
			case contract.Workflow2Stop:
				workflows.Stop(body)
				return nil
			case contract.Workflow2Items:
				workflows.Items(body.Run)
				return nil
			}
			if save, ok := message.Body.(contract.SaveDiff); ok {
				closing.Store(true)
				var report *contract.DiffSavedRequest // one try: a retry of the report sends this one again
				archive := func(ctx context.Context) error {
					if report == nil {
						if err := b.stopComputer(); err != nil {
							log.Printf("closeBox: stop computer: %v", err)
						}
						saved := saveDiff(ctx, work, b.Archives(), hello.Session, save.Name, hello.Repos, runGit)
						report = &saved
					}
					return client.DiffSaved(ctx, *report)
				}
				if h == nil {
					return retryClose(ctx, time.After, archive)
				}
				return closeBox(ctx, h, transcript, files, time.After, archive)
			}
			if runner == nil {
				// A stale harness message must not tear down the checkout or its jobs.
				log.Printf("compute-only box: ignored %s", message.Body.BoxMessageType())
				return nil
			}
			return runner.Handle(ctx, message)
		}, func(connected bool) {
			if connected {
				// The channel marks the workspace ready before a restored agent can dispatch.
				if channels.Load() == 0 {
					for _, run := range hello.Workflows2 {
						workflows.Start(ctx, run)
					}
				}
				go func() {
					if err := mcpCat.Refresh(); err != nil && ctx.Err() == nil {
						log.Printf("MCP connect refresh: %v", err)
					}
				}()
				select {
				case b.states <- struct{}{}:
				default:
				}
			}
			ReconcileOnReconnect(ctx, connected, &channels, workflows, hello.Session, client.Workflow2List)
			if !connected {
				stopShell()
			}
		})
	}()
	return waitRun(ctx, b.errs, runnerErrs, done, &closing)
}
