package engine

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// RuntimeHost attaches to existing workers only within an admitted activation.
// Starting or stopping an account container belongs to the provider gate.
type RuntimeHost interface {
	Serve(context.Context, private.Activation, contract.SessionID, string, http.Handler) error
	Resume(context.Context, private.Activation, contract.SessionID, string, http.Handler) error
	Retire(context.Context, private.Activation, contract.SessionID, string) error
}

type conversationRuntime struct {
	ctx     context.Context
	links   context.Context
	reap    chan struct{}
	host    RuntimeHost
	handler func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler
}

// SetRuntime stops recovery and retirement with the engine. Only the
// worker links outlive that signal, until the model drain finishes.
func (s *Service) SetRuntime(ctx, links context.Context, host RuntimeHost, handler func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler) {
	s.runtime = conversationRuntime{ctx: ctx, links: links, host: host, handler: handler, reap: make(chan struct{}, 1)}
	go s.runRetirements(ctx)
}

// The transaction that took the turn's inputs already chose its owner. Never
// resolve a profile again here, even on a reconnect after a profile edit.
func (s *Service) runtimeTarget(session store.Session, agentKey string, c store.Conversation) runtimeTarget {
	if c.Activation == (private.Activation{}) {
		return runtimeTarget{}
	}
	binding := private.Conversation{Session: session.ID, Room: session.Room, Agent: agentKey, Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}
	var reportedWait, yielded bool
	return runtimeTarget{turn: c.Turn, binding: binding, serve: func(ctx context.Context, messages <-chan contract.BoxMessage) error {
		if s.runtime.host == nil || binding.Generation == "" {
			return errors.New("no provider runtime for this conversation")
		}
		claim, err := s.store.ClaimWorker(ctx, binding, c.Turn)
		if err != nil {
			return err
		}
		attach := s.runtime.host.Serve
		if claim.Fresh {
			// A new generation leaves its predecessor without a conversation. It is retired in the background, never
			// before this one starts: the generation fence already keeps it from acting.
			s.reapWorkers()
		} else {
			attach = s.runtime.host.Resume
		}
		link, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		handler := s.runtime.handler(binding, messages, func() { cancel(providerhost.ErrDisconnected) })
		if drain, ok := handler.(interface {
			Start(contract.TurnID) bool
			Resume(contract.TurnID)
			CloseLink()
		}); ok {
			defer drain.CloseLink()
			// AgentTurn is queued once, before launch. Admit it here: skipping
			// the frame on a delayed GET would strand it without a replay.
			// A reconnect after agent.started has no new prompt to deliver.
			if agentKey != "" && !claim.AgentStarted {
				if !drain.Start(c.Turn) {
					err = providerhost.ErrLinkNotStarted
				}
			} else if c.Harness == contract.HarnessPig && !claim.Fresh && (c.Preflight == store.RuntimeGranted || claim.AgentStarted) {
				drain.Resume(c.Turn)
			}
		}
		if session.Standing {
			handler = s.standingHandler(session.ID, handler)
		}
		if err == nil {
			err = attach(link, c.Activation, session.ID, c.Generation, handler)
		}
		// Restore only this attempt's proof of non-admission, even when
		// shutdown canceled lookup or launch. Once exec starts, a disconnect
		// is ambiguous and must retain the claim for strict resume.
		capacity := errors.Is(err, providerhost.ErrCapacity)
		lost := errors.Is(err, providerhost.ErrRuntimeLost)
		unopened := claim.Fresh || claim.Pending != ""
		if unopened {
			switch {
			case errors.Is(err, providerhost.ErrLinkNotStarted) || capacity || lost:
				if releaseErr := s.store.RefuseWorker(context.WithoutCancel(ctx), binding, claim); releaseErr != nil {
					return releaseErr
				}
			case errors.Is(err, providerhost.ErrConversationLost) && !claim.Fresh:
				// A strict resume found an expired park before the new turn ran.
				if releaseErr := s.store.ReplaceExpiredWorker(context.WithoutCancel(ctx), binding, claim.Pending); releaseErr != nil {
					return releaseErr
				}
			}
		}
		if cause := context.Cause(link); cause != nil {
			return cause
		}
		if lost {
			s.providerGate.RecoverLostRuntime(c.Activation)
		}
		if capacity && unopened {
			// One waiting link may yield one warm session, not a different
			// one on every retry while the first worker is still parking.
			if !yielded && c.Harness == contract.HarnessPig {
				yielded = s.live.YieldIdleRuntime(binding.Activation.Generation)
			}
			// One live label for the waiting session, not a turn heartbeat.
			// Don't advance the durable progress clock on a provider refusal.
			if claim.Pending != "" && !reportedWait {
				reportedWait = true
				activity := contract.TurnActivity{Session: session.ID, Turn: claim.Pending, Kind: contract.ActivityModelWait, Label: "Waiting for a provider slot"}
				if handle, ok := s.live.LookupSession(session.ID); ok {
					if event, err := s.engineEvent(session.Room, activity); err == nil {
						handle.PublishActivity(session.Room, activity, event)
					}
				}
			}
		}
		// A failed worker or link ends only this conversation. A provider is
		// paused only when its quota is gone.
		return err
	}}
}

func staleConversation() *contract.Error {
	return &contract.Error{Code: contract.ErrConflict, Message: "the conversation or its compute workspace is no longer current"}
}

// currentConversation is the one check of a runtime conversation's request, read in one snapshot: the activation still
// serves, the session is open in the binding's room, the binding's generation, workspace, activation and model are its
// current conversation on the box's current workspace, and pin is live on them. It returns what it checked, so a caller
// acts on that snapshot and never reads the session or conversation again.
func (s *Service) currentConversation(ctx context.Context, c private.Conversation, pin private.Pin) (store.Session, store.Conversation, *contract.Error) {
	session, current, err := s.store.CheckConversation(ctx, c, pin)
	return session, current, conversationProblem(err)
}

// conversationProblem is how a runtime sees a refused conversation check.
func conversationProblem(err error) *contract.Error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrTaskEnded):
		return &contract.Error{Code: contract.ErrStale, Message: err.Error()}
	case errors.Is(err, store.ErrConversationHeld):
		return &contract.Error{Code: contract.ErrConflict, Message: "activation_changed"}
	case errors.Is(err, store.ErrNotFound):
		return staleConversation()
	}
	return failure(err)
}

func (s *Service) CheckConversation(ctx context.Context, c private.Conversation, p private.Pin) *contract.Error {
	_, _, problem := s.currentConversation(ctx, c, p)
	return problem
}

// CheckRuntimeAdmission fences new work without rejecting a late receipt,
// transcript, stop or output from the same conversation.
func (s *Service) CheckRuntimeAdmission(ctx context.Context, session contract.SessionID) *contract.Error {
	return conversationProblem(s.store.CheckTaskAdmission(ctx, session))
}

func (s *Service) computeCoreReady(session contract.SessionID) bool {
	handle, ok := s.lookupSession(session)
	if !ok {
		return false
	}
	ready := handle.Channel().ComputeCoreReady()
	handle.Unlock()
	return ready
}

// WorkspaceCoreReady reports whether c's connected compute box currently reports core-tools readiness.
func (s *Service) WorkspaceCoreReady(c private.Conversation) bool {
	return s.computeCoreReady(c.Session)
}

// PrepareRuntimeStart renders mode-dependent TurnStart.Instructions right at worker GET handoff
// using the worker's actual reported toolMode (never guessing before turns.bind or reconnect).
func (s *Service) PrepareRuntimeStart(ctx context.Context, c private.Conversation, start *contract.TurnStart, workerMode contract.ToolMode) *contract.Error {
	if c.Agent != "" || start == nil {
		return nil
	}
	session, current, problem := s.currentConversation(ctx, c, private.Pin{})
	if problem != nil {
		return problem
	}
	computeBox, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return failure(err)
	}
	vars, problem := s.currentPrompt(ctx, session, computeBox.Size)
	if problem != nil {
		return problem
	}
	if workerMode == contract.ToolModeCore {
		vars.CoreTools = true
		vars.Harness = current.Harness
	}
	start.Instructions = prompt.Session(vars)
	if current.Turn == start.Turn && current.Harness == contract.HarnessAgy && workerMode != contract.ToolModeCore {
		guide, err := prompt.AgyTools()
		if err != nil {
			return failure(err)
		}
		start.Instructions += "\n\n" + guide
	}
	return nil
}

// ReportWorkerToolMode records the actual selected tool mode a live worker advertises on /v1/box/channel.
// An absent header defaults to legacy, never a 409 conflict.
func (s *Service) ReportWorkerToolMode(c private.Conversation, mode contract.ToolMode) {
	handle, ok := s.lookupSession(c.Session)
	if !ok {
		return
	}
	if c.Agent != "" {
		handle.SetAgentToolMode(c.Agent, mode)
		handle.Unlock()
		return
	}
	if link := handle.Runtime(); link != nil && link.Generation == c.Generation && link.Workspace == c.Workspace {
		link.SetToolMode(mode)
	}
	handle.Unlock()
}

func (s *Service) agentCoreMode(session contract.SessionID, agent string) contract.ToolMode {
	handle, ok := s.lookupSession(session)
	if !ok {
		return contract.ToolModeLegacy
	}
	mode := handle.AgentToolMode(agent)
	handle.Unlock()
	return mode
}

func (s *Service) selectToolMode(ctx context.Context, session contract.SessionID) (contract.ToolMode, *contract.Error) {
	modes := contract.WorkerToolModes(ctx)
	if os.Getenv("DYNA_DISABLE_CORE_TOOLS") != "1" &&
		contract.SupportsCoreTools(modes) &&
		s.computeCoreReady(session) {
		return contract.ToolModeCore, nil
	}
	if !contract.SupportsLegacyTools(modes) {
		return "", &contract.Error{Code: contract.ErrUnavailable, Message: "core-mode conversation cannot reopen without core-tools readiness"}
	}
	return contract.ToolModeLegacy, nil
}

func (s *Service) RuntimeChannel(ctx context.Context, c private.Conversation, drained contract.TurnID) (contract.TurnID, contract.TurnID, *contract.Error) {
	inherited, stop, err := s.store.RuntimeChannel(ctx, c, drained)
	return inherited, stop, conversationProblem(err)
}

// CheckRuntimeStart runs just before a replay reaches the worker. Its queued
// output can have settled this turn since the dispatch transaction.
func (s *Service) CheckRuntimeStart(ctx context.Context, c private.Conversation, turn contract.TurnID) *contract.Error {
	session, current, problem := s.currentConversation(ctx, c, private.Pin{})
	if problem != nil {
		return problem
	}
	if session.Turn != turn || current.Turn != turn || current.Preflight == store.RuntimeGranted {
		return &contract.Error{Code: contract.ErrStale, Message: "turn start is no longer needed"}
	}
	return nil
}

func (s *Service) GrantRuntimeContext(ctx context.Context, c private.Conversation, turn contract.TurnID) *contract.Error {
	return conversationProblem(s.store.GrantRuntimeContext(ctx, c, turn))
}

func (s *Service) RuntimeHello(ctx context.Context, c private.Conversation) (contract.RuntimeHello, *contract.Error) {
	var hello contract.RuntimeHello
	session, current, err := s.store.OpenRuntimeConversation(ctx, c)
	if err != nil {
		return hello, conversationProblem(err)
	}
	mode, problem := s.selectToolMode(ctx, session.ID)
	if problem != nil {
		return hello, problem
	}
	s.ReportWorkerToolMode(c, mode)
	var servers []string
	var github, discord bool
	if mode != contract.ToolModeCore {
		var err error
		servers, err = s.runtimeMCP(session, current)
		if err != nil {
			return hello, failure(err)
		}
		account, err := s.store.GitHubAccount(ctx, session.Room)
		if err != nil {
			return hello, failure(err)
		}
		github, discord = s.sessionTools(ctx, session.ID, account)
	} else if current.ToolPolicy == "workflow-read" {
		// Preserve pre-cutover read-only GitHub visibility for bash-less workflow agents
		// until the follow-up PR replaces it with github_read (no room add-ons).
		account, err := s.store.GitHubAccount(ctx, session.Room)
		if err != nil {
			return hello, failure(err)
		}
		github, _ = s.sessionTools(ctx, session.ID, account)
	}
	hello = contract.RuntimeHello{
		Session: session.ID, Generation: current.Generation, Harness: current.Harness, Model: current.Model, CompactTokens: current.CompactTokens,
		ModelInstructions: prompt.ModelInstructions(current.Model), TextOnlyModels: s.profiles.TextOnlyModels(),
		MCP: servers, GitHub: github && !slices.Contains(servers, "github"), ToolMode: mode,
	}
	if c.Agent != "" {
		instructions := prompt.Core
		if mode == contract.ToolModeCore {
			instructions = prompt.CoreAgent
		}
		hello.Agent, hello.Workdir, hello.Instructions = true, current.AgentDir, instructions
		return hello, nil
	}
	compute, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return hello, failure(err)
	}
	workdir := "/box/work"
	if session.Repo != "" {
		workdir, err = box.RepoFolder(session.Repo)
		if err != nil {
			return hello, failure(err)
		}
	}
	vars, problem := s.currentPrompt(ctx, session, compute.Size)
	if problem != nil {
		return hello, problem
	}
	if mode == contract.ToolModeCore {
		vars.CoreTools = true
		vars.Harness = current.Harness
	}
	hello.Instructions, hello.Workdir = prompt.Session(vars), workdir
	hello.Root, hello.Discord = vars.Role == prompt.Root, discord
	hello.SearchWeb = current.Harness == contract.HarnessAgy
	return hello, nil
}

func (s *Service) RuntimeTurnOutput(ctx context.Context, c private.Conversation, out contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	if c.Agent != "" {
		return contract.TurnOutputResponse{}, forbidden()
	}
	session, current, problem := s.currentConversation(ctx, c, private.Pin{Output: out.Turn})
	if problem != nil {
		return contract.TurnOutputResponse{}, problem
	}
	// Idempotent settlement after a lost acknowledgment goes to EndTurn's
	// existing result comparison. Never ask a later turn for the earlier jobs.
	if session.Turn == out.Turn {
		// Before preflight, a startup refusal may be reported synchronously
		// by the reader. After preflight, no replay can still be in flight.
		safe := current.Preflight == store.RuntimeGranted || current.Preflight == store.RuntimeStopping
		refusal := out.Outcome == contract.TurnFailed && out.Cause == contract.CauseSetupFailed
		if out.AwaitReplay && !safe && !refusal {
			return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "waiting for the worker to finish reading the turn"}
		}
		snapshot, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.sealRuntimeTools(snapshot, c.Session, out.Turn); err != nil {
			return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "waiting for the turn's engine calls"}
		}
		jobs, host, err := s.computeJobs(snapshot, c.Session, c.Workspace, out.Turn)
		if err != nil {
			return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "waiting for the compute job snapshot"}
		}
		out.Jobs, out.HostJobs, out.ShellJobs = jobs, host, len(jobs)
	}
	response, problem := s.TurnOutput(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}, out)
	if problem == nil {
		// Only an authenticated first settlement is evidence. The ordinary
		// box output route and replay acknowledgments never report it. This
		// observation has no effect on admission, retry or account selection.
		if session.Turn == out.Turn && confirmedAgyModelQuota(c, out, s.now()) {
			slog.Info("Antigravity model quota exhausted", "generation", c.Activation.Generation, "model", c.Model.ID, "reset", time.UnixMilli(out.AgyModelQuotaUntil).UTC())
		}
		if handle, ok := s.lookupSession(c.Session); ok {
			handle.RuntimeSettled(out.Turn)
			handle.Unlock()
		}
	}
	return response, problem
}

// The model and serving generation belong to the checked link, not the worker.
func confirmedAgyModelQuota(c private.Conversation, out contract.TurnOutputRequest, now time.Time) bool {
	return c.Activation.Provider == contract.ProviderAgy && c.Model.ID != "" && out.Model == c.Model.ID &&
		out.Outcome == contract.TurnFailed && out.Cause == contract.CauseModelFailed && out.ModelRetryAfterSeconds > 0 &&
		out.AgyModelQuotaUntil > now.UnixMilli() && out.AgyModelQuotaUntil <= now.Add(time.Duration(out.ModelRetryAfterSeconds)*time.Second+time.Second).UnixMilli()
}

func (s *Service) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, req contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
	var response contract.DeliveryDoneResponse
	if c.Agent != "" {
		return response, forbidden()
	}
	return response, conversationProblem(s.store.RuntimeDeliveryDone(ctx, c, turn, req.Delivery))
}
