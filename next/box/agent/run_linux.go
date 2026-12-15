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
	"strings"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/computer"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/mcpfs"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const engineSocket = "/run/dyna/engine/engine.sock"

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
	if err := os.MkdirAll(workdir, 0755); err != nil {
		return err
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
	// Link /box/mcp to the container's read-only per-box FUSE submount (/run/dyna/mcpfs/tree).
	// On restart with an existing /box volume, replace any prior symlink or empty placeholder dir,
	// or remove a dangling symlink if mcpfs is unavailable on this host.
	mcpLink := filepath.Join(b.Home, "mcp")
	mcpTarget := filepath.Join(b.RunDir, "mcpfs", "tree")
	if info, serr := os.Stat(mcpTarget); serr == nil && info.IsDir() {
		_ = os.Remove(mcpLink)
		if err := os.Symlink(mcpTarget, mcpLink); err != nil {
			log.Printf("mcpfs link %s -> %s: %v", mcpLink, mcpTarget, err)
		}
	} else if target, lerr := os.Readlink(mcpLink); lerr == nil && target == mcpTarget {
		_ = os.Remove(mcpLink)
	}
	addedServers, roomMCP, problems, err := roomAddons(hello.Root, b.WorkspaceLayout).applyAll(ctx)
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
	jobs := shell.New(shell.Config{After: time.After, Report: func(r contract.ShellJobEndedRequest) error { return client.ShellJobEnded(ctx, r) }, Running: func(r contract.ShellJobRunningRequest) error { return client.ShellJobRunning(ctx, r) }, Host: client.HostRun, HostStop: client.HostStop})
	defer jobs.Close()
	client.shellJobs = jobs.Running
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
	// A workflow agent's post goes to its parent, with each path read from its folder.
	agentPost := func(ctx context.Context, id contract.AgentID, dir, text string, paths []string) error {
		req := contract.AgentPostRequest{ID: id, Text: text}
		mcpMount := cmp.Or(tools.MCPMount, "/box/mcp")
		mcpRunDir := cmp.Or(tools.MCPRunDir, "/run/dyna/mcpfs")
		for _, path := range paths {
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			// Never allow workflow agent file attachments to read or trigger lazy reads under
			// either the public /box/mcp alias or the resolved /run/dyna/mcpfs tree.
			cleaned := filepath.Clean(path)
			resolved := compute.ResolvePathBestEffort(path)
			for _, root := range []string{mcpMount, mcpRunDir} {
				for _, cand := range []string{cleaned, resolved} {
					if cand == root || strings.HasPrefix(cand, root+string(filepath.Separator)) {
						return fmt.Errorf("workflow agent attachments cannot read %s", root)
					}
				}
			}
			attachment, err := post.UploadHTTP(ctx, client.http, "", path)
			if err != nil {
				return err
			}
			req.Attachments = append(req.Attachments, attachment)
		}
		return client.AgentPost(ctx, req)
	}
	// The engine sends Dyna calls that need workspace files or the desktop here.
	dynaTools, err := dynamcp.New(client.forward, dynamcp.BoxTools(filepath.Join(b.RunDir, "agent.sock")), post.Preparer{Room: hello.Room, Dir: workdir, Render: visual.Preview, Upload: func(ctx context.Context, path string) (contract.Attachment, error) {
		return post.UploadHTTP(ctx, client.http, "", path)
	}}, hello.Discord)
	if err != nil {
		return err
	}
	computeCalls := &compute.Server{Executor: tools, Workspace: workspace, Dir: workdir, AgentDir: piDir, Attach: client.Attach, Post: agentPost, Dyna: dynaTools.ToolCall, Answer: client.ComputeAnswer, MCP: roomMCP}
	defer computeCalls.CloseMCP()
	mcpCat := newMCPCatalog(ctx, computeCalls, filepath.Join(b.RunDir, "mcpfs", mcpfs.SocketName), b.AddonBundles(hello.Root))
	mcpCat.workspace = workspace
	mcpCat.authFn = client.MCPAuthorize
	mcpCat.notice = func(text string) { go notice(text) }
	defer mcpCat.Close()
	client.workspace = workspace
	client.mcpInvoke = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPInvokeRequest) (contract.MCPInvokeResponse, *contract.Error) {
		if srv, ok := computeCalls.GetMCP(req.Server); ok {
			authReq.Binding = srv.Binding
		}
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPInvokeResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPInvokeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP invocation denied"}
		}
		return computeCalls.CallTool(rctx, ctx, req.Server, req.Tool, req.Arguments, auth.RootOnly, auth.Binding)
	}
	client.mcpRead = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, req contract.MCPReadRequest) (contract.MCPReadResponse, *contract.Error) {
		if srv, ok := computeCalls.GetMCP(req.Server); ok {
			authReq.Binding = srv.Binding
		}
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPReadResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP resource read denied"}
		}
		data, rerr := computeCalls.ReadResource(rctx, ctx, req.Server, req.URI, auth.RootOnly, auth.Binding)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: rerr.Error()}
			}
			if errors.Is(rerr, os.ErrPermission) {
				return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: rerr.Error()}
			}
			return contract.MCPReadResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: rerr.Error()}
		}
		return contract.MCPReadResponse{Data: data}, nil
	}
	client.mcpCatalog = func(rctx context.Context, authReq contract.MCPAuthorizeRequest, _ contract.MCPCatalogRequest) (contract.MCPCatalogResponse, *contract.Error) {
		auth, problem := client.MCPAuthorize(rctx, authReq)
		if problem != nil {
			return contract.MCPCatalogResponse{}, problem
		}
		if !auth.Allowed {
			return contract.MCPCatalogResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "MCP catalog access denied"}
		}
		servers := mcpCat.AuthorizedCatalog(auth.AllowedServers)
		raw, merr := json.Marshal(servers)
		if merr != nil {
			return contract.MCPCatalogResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: merr.Error()}
		}
		return contract.MCPCatalogResponse{Servers: raw}, nil
	}
	_ = mcpCat.Apply(ctx, roomMCP)
	go mcpCat.Run(ctx)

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
		mux.Handle("/dyna/", dynaTools)
		runner = &Runner{}
	}
	go func() { b.errs <- server.Serve(b.listener) }()
	if runner != nil {
		turn := runner.Turn
		// An owner's own server named github comes first.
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
		err = pig.WriteAgentMCPConfig(mcpPath, dynaTools.Description(), !hello.Root, addedServers)
		if err != nil {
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
			TaskCompleted:     func(turn contract.TurnID) bool { return dynaTools.TaskCompleted(turn) || completed.Completed(turn) },
			Extensions:        []extension.InlineExtension{dynaext.Extension(dynaext.Config{Tools: tools.Bind(contract.ToolScope{Dir: workdir}), Turn: turn, Dyna: dynaTools, Interrupts: interrupts, OnTaskCompleted: completed.Record})},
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
		steered := func(sender contract.Interrupt) { jobs.StepAside(sender); interrupts.Send(sender) }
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
			box := agentBox{Shell: shell, AgentDir: piDir, Workdir: workdir, Core: hello.WorkerInstructions, Notice: func(text string) { go notice(text) }, MCP: workflowMCP, ReadMCP: workflowReadMCP}
			box.Post = func(ctx context.Context, id contract.AgentID, text string, paths []string) error {
				return agentPost(ctx, id, cmp.Or(turn.Dir, workdir), text, paths)
			}
			return openAgent(ctx, box, models, turn, dir, schema, toolCall)
		}
		activityTicks := time.NewTicker(time.Second)
		defer activityTicks.Stop()
		go activity.run(ctx, activityTicks.C, client.TurnActivity)
		runner.Harness, runner.Setup, runner.Attach, runner.Steered = h, setup, client.Attach, steered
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
					if err := mcpCat.Refresh(ctx); err != nil && ctx.Err() == nil {
						log.Printf("mcpfs refresh: %v", err)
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
					if err := mcpCat.Refresh(ctx); err != nil && ctx.Err() == nil {
						log.Printf("mcpfs connect refresh: %v", err)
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
