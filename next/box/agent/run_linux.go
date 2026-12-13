//go:build linux

package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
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
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const engineSocket = "/run/dyna/engine/engine.sock"

// boxHarness is what runs a box's turns: the session's Pi, or a crew.
type boxHarness interface {
	harness.Harness
	Done() <-chan struct{}
}

// crewInstructions follows the shared core with Claude Code's workflow worker instructions, adapted for Dyna.
// The step's schema goes in the prompt because providers don't support arbitrary JSON Schemas as tool parameters.
func crewInstructions(core string, schema json.RawMessage, tree, main string) string {
	text := core + "\n\n# Your role: workflow worker\n\nYou are a worker spawned by a workflow script. Use the tools available to complete the task.\n\n"
	if len(schema) > 0 {
		text += schemaInstructions(schema)
	} else {
		text += `Your final text is returned verbatim to the calling script as its return value, and no person reads it, so it is the literal result (data, JSON or text) with no confirmation such as "Done."; asked for JSON, give the raw JSON alone, without fences or prose. A post does not reach the script.
`
	}
	const jobs = " Nothing wakes a worker, and ending your turn ends the step. So wait for a job inside the turn with job output, which waits until the job ends, despite the rule above."
	if tree == "" {
		return text + "\n---\nOther workers share this box and this working tree: stay within the work your prompt gives you." + jobs + "\n"
	}
	return text + "\n---\nYou are running in an isolated git worktree at `" + tree + "` (a separate working copy of the repo). Changes you make here do not affect the main working directory (`" + main + "`) or other workers. Work normally — what you leave here, except ignored files, is committed and pushed for you when you end. Cargo builds share CARGO_TARGET_DIR with the other workers, so reach a binary with cargo run or through that folder, not through ./target." + jobs + "\n"
}

// Run starts the desktop service and the workspace shared by local and hosted harnesses.
func Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := NewClient(engineSocket)
	errs := make(chan error, 4)
	states := make(chan struct{}, 1)
	var computerRunning atomic.Bool
	desktop, closeComputer, err := computer.Serve(ctx, "/run/dyna/agent.sock", errs, func(running bool) {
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
	return boxStart{home: "/box", runDir: "/run/dyna", listener: listener, stopComputer: desktop.Stop, states: states, errs: errs}.serve(ctx, client)
}

// boxStart holds the box's mounts, loopback listener and desktop service.
type boxStart struct {
	home, runDir string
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
		if hello.Workflow != nil {
			return errors.New("a v1 workflow crew requires an in-box harness")
		}
	}
	piDir := filepath.Join(b.home, "pi")
	work := filepath.Join(b.home, "work")
	workdir := work
	if len(hello.Repos) > 0 {
		workdir = filepath.Join(workdir, string(hello.Repos[0].Name))
	}
	if err := os.MkdirAll(workdir, 0755); err != nil {
		return err
	}
	setup := func(ctx context.Context) error {
		return setupRepos(ctx, work, filepath.Join(b.home, "state/setup"), hello.Repos, hello.GitName, hello.GitEmail, hello.GitSigningKey, runGit)
	}
	if err := setup(ctx); err != nil && hello.ComputeOnly {
		return fmt.Errorf("repository setup: %w", err)
	}
	steps.Done("repository setup")
	for _, link := range []struct{ path, target string }{
		{filepath.Join(piDir, "AGENTS.md"), filepath.Join(b.runDir, "instructions/global/AGENTS.md")},
		{filepath.Join(work, "AGENTS.md"), filepath.Join(b.runDir, "instructions/room/AGENTS.md")},
	} {
		if err := os.MkdirAll(filepath.Dir(link.path), 0700); err != nil {
			return err
		}
		if err := os.Remove(link.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(link.target, link.path); err != nil {
			return err
		}
	}
	addedServers, problems, err := roomAddons(hello.Root, b.home, b.runDir).apply(ctx)
	if err != nil {
		return err
	}
	// A runtime that runs elsewhere reaches the room's own servers through compute; the engine serves it GitHub itself.
	roomMCP := map[string]compute.MCPServer{}
	for name, server := range addedServers {
		roomMCP[name] = compute.MCPServer{URL: server.URL, Headers: server.Headers, Command: server.Command, Args: server.Args}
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
	jobs := shell.New(shell.Config{After: time.After, Report: func(r contract.ShellJobEndedRequest) error { return client.ShellJobEnded(ctx, r) }, Running: func(r contract.ShellJobRunningRequest) error { return client.ShellJobRunning(ctx, r) }, Host: client.HostRun, HostStop: client.HostStop})
	defer jobs.Close()
	client.shellJobs = jobs.Running
	// Every harness runs read, write, edit, bash and job through the executor. The session's calls belong to the runner's turn.
	tools := compute.New(jobs)
	// A workflow agent's commands take turns at builds through the build lock's shims, and post through their own socket.
	shims := filepath.Join(piDir, "build-lock")
	builds, err := newBuildLock(shims, buildLockHold)
	if err != nil {
		return err
	}
	defer builds.listener.Close()
	tools.AgentShell = func(ctx context.Context, id contract.AgentID) (string, error) {
		return client.agentShell(ctx, id, filepath.Join(b.runDir, "runs"), shims)
	}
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

	mux := http.NewServeMux()
	// The checkout's git remote and sccache use these routes in both modes.
	mux.Handle("/build-cache/", http.StripPrefix("/build-cache", BuildCacheRoute(filepath.Join(b.runDir, "build-cache/cache.sock"))))
	server := &http.Server{Handler: mux}
	defer server.Close()
	agentConfig := AgentsConfig{Workspace: workspace, Engine: client, Slots: hello.AgentSlots}
	var runner *Runner
	var sandboxTools *sandboxmcp.Server
	var dynaTools *dynamcp.Server
	var runnerErrs <-chan error
	var done <-chan struct{}
	var h boxHarness
	var crew *Crew
	var files func() []string
	var transcript *Transcript
	if hello.ComputeOnly {
		mux.Handle("/git/", gitRoute(filepath.Join(b.runDir, "engine/engine.sock")))
	} else {
		if err := ai.ConfigureHTTPDispatcher(int(contract.ModelWireIdleTimeout.Milliseconds())); err != nil {
			return err
		}
		dynaTools, err = dynamcp.New(client.forward, dynamcp.BoxTools(filepath.Join(b.runDir, "agent.sock")), post.Preparer{Room: hello.Room, Dir: workdir, Render: visual.Preview, Upload: func(ctx context.Context, path string) (contract.Attachment, error) {
			return post.UploadHTTP(ctx, client.http, "", path)
		}}, hello.Discord)
		if err != nil {
			return err
		}
		mux.Handle("/shell/", http.StripPrefix("/shell", jobs.Handler()))
		mux.Handle("/", ModelRoute(engineSocket))
		mux.Handle("/dyna/", dynaTools)
		mux.Handle(agyDynaPath, dynaTools.Agy())
		runner = &Runner{}
		sandboxTools = sandboxmcp.New(tools.Bind(contract.ToolScope{Dir: workdir}), runner.Turn, nil)
		mux.Handle(agySandboxPath, sandboxTools)
	}
	go func() { b.errs <- server.Serve(b.listener) }()
	if runner != nil {
		turn := runner.Turn
		// The session's Pi and every crew worker take the same servers. An owner's own server named github comes first.
		if _, taken := addedServers["github"]; hello.GitHub && !taken {
			addedServers["github"] = pig.GitHubServer()
		}
		workflowMCP, workflowReadMCP, err := writeWorkflowMCP(piDir, addedServers)
		if err != nil {
			return err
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
		mcpPath := filepath.Join(piDir, "mcp.json")
		err = pig.WriteAgentMCPConfig(mcpPath, dynaTools.Description(), !hello.Root && hello.Workflow == nil, addedServers)
		if err != nil {
			return err
		}
		activity := &activity{}
		transcript = NewTranscript(client, sessions)
		var steered func(contract.Interrupt) // a crew's script takes no input, so its workers' commands never step aside
		if hello.Workflow != nil {
			open := func(ctx context.Context, profile contract.WorkflowProfile, folder, dir string, document json.RawMessage, schema *jsonschema.Schema) (crewWorker, error) {
				tree := dir
				if dir == workdir {
					tree = ""
				}
				c := workerConfig(pig.Config{AgentDir: piDir, SessionDir: sessions, Notice: func(text string) { go notice(text) }}, profile, folder, dir)
				c.Instructions, c.NoSkills = crewInstructions(hello.WorkerInstructions, document, tree, workdir), true
				if schema != nil {
					c.ResultTool = structuredOutput(schema)
				}
				c.Extensions = []extension.InlineExtension{dynaext.Extension(dynaext.Config{Tools: tools.Bind(contract.ToolScope{Dir: dir, Worker: true}), Dyna: dynaTools, Worker: true})}
				return pig.Open(ctx, c)
			}
			config := CrewConfig{Workflow: *hello.Workflow, Engine: client, Open: open, Transcript: transcript, Workdir: workdir, Sessions: sessions, State: piDir}
			if len(hello.Repos) > 0 {
				config.Branch, config.Base = hello.Repos[0].Branch, hello.Repos[0].Commit
			}
			crew, err = NewCrew(config)
			if err != nil {
				return err
			}
			if err := crew.Export(); err != nil {
				return err
			}
			h, files = crew, crew.Files
		} else if hello.Harness == contract.HarnessAgy {
			if err := ListenAgyExit(ctx, engineSocket); err != nil {
				return fmt.Errorf("agy is not started: the box cannot listen on %s for its exit: %w", contract.AgyExitAddr, err)
			}
			session, err := openAgy(ctx, hello, contract.AgyExitAddr, workdir, sessions, contract.AgyStateDir, agyContextFiles, activity, func(text string) { go notice(text) })
			if err != nil {
				return err
			}
			h, files = session, func() []string { return []string{session.SessionFile()} }
			steered = func(sender contract.Interrupt) { jobs.StepAside(sender) }
			sandboxTools.BindAgy(session.Harness)
		} else {
			rec, err := adoptHandoff(hello, handoffMarker)
			if err != nil {
				return err
			}
			open, next, err := planOpen(rec, sessions, hello.Fresh)
			if err != nil {
				return err
			}
			interrupts := dynaext.NewInterrupts()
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
				Extensions:        []extension.InlineExtension{dynaext.Extension(dynaext.Config{Tools: tools.Bind(contract.ToolScope{Dir: workdir}), Turn: turn, Dyna: dynaTools, Interrupts: interrupts})},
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
			h, files, steered = piHarness, func() []string { return []string{session.SessionFile()} }, func(sender contract.Interrupt) { jobs.StepAside(sender); interrupts.Send(sender) }
		}
		defer h.Close()
		agentConfig.Sessions, agentConfig.Transcript = sessions, transcript
		agentConfig.Open = func(ctx context.Context, turn contract.AgentTurn, dir string, toolCall func()) (agentSession, error) {
			models := WorkerModels(turn.Key(), hello.TextOnlyModels...)
			var shell string
			if slices.Contains(turn.Tools, "bash") {
				var err error
				if shell, err = tools.AgentShell(ctx, turn.ID); err != nil {
					return nil, err
				}
			}
			box := agentBox{Shell: shell, AgentDir: piDir, Workdir: workdir, Core: hello.WorkerInstructions, Notice: func(text string) { go notice(text) }, MCP: workflowMCP, ReadMCP: workflowReadMCP}
			box.Post = func(ctx context.Context, id contract.AgentID, text string, paths []string) error {
				return agentPost(ctx, id, cmp.Or(turn.Dir, workdir), text, paths)
			}
			return openAgent(ctx, box, models, turn, dir, toolCall)
		}
		activityTicks := time.NewTicker(time.Second)
		defer activityTicks.Stop()
		go activity.run(ctx, activityTicks.C, client.TurnActivity)
		runner.Harness, runner.Setup, runner.Attach, runner.Steered = h, setup, client.Attach, steered
		if crew == nil {
			// A crew's workers each read their own models.json, written when the worker opens.
			runner.Models = writeModels
		}
		runnerErrs, done = runner.Errors(), h.Done()
	}
	var agents *Agents
	var workflows *Workflows
	if crew == nil {
		agents = NewAgents(ctx, agentConfig)
		upload := func(ctx context.Context, path string) (contract.Attachment, error) {
			return post.UploadHTTP(ctx, client.http, "", path)
		}
		workflows = NewWorkflows(WorkflowsConfig{Engine: client, Agents: agents, Workdir: workdir, Trees: filepath.Join(work, ".runs"), Upload: upload, Builds: builds, Slots: hello.AgentSlots})
		if len(hello.Repos) > 0 {
			workflows.config.Branch = hello.Repos[0].Branch
		}
	}
	if h != nil {
		if agents != nil {
			sessionFiles := files
			files = func() []string { return append(sessionFiles(), agents.Files()...) }
		}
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
			case contract.AgentReady:
				if agents != nil {
					agents.RemoteReady(body.ID)
				}
				return nil
			case contract.AgentStop:
				if agents != nil {
					agents.Stop(body.ID)
				}
				return nil
			case contract.Workflow2Start:
				if workflows != nil {
					workflows.Start(ctx, body.Run)
				}
				return nil
			case contract.Workflow2Steer:
				if workflows != nil {
					go workflows.Steer(ctx, body)
				}
				return nil
			case contract.Workflow2Stop:
				if workflows != nil {
					workflows.Stop(body)
				}
				return nil
			case contract.Workflow2Items:
				if workflows != nil {
					workflows.Items(body.Run)
				}
				return nil
			case contract.WorkflowReload:
				if crew != nil {
					crew.Reload(body.Workflow)
				}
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
						saved := saveDiff(ctx, work, filepath.Join(b.home, "shared/archives"), hello.Session, save.Name, hello.Repos, runGit)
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
				if workflows != nil && channels.Load() == 0 {
					for _, run := range hello.Workflows2 {
						workflows.Start(ctx, run)
					}
				}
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
