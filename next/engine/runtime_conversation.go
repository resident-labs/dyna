package engine

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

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
	reap    chan struct{}
	host    RuntimeHost
	handler func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler
}

func (s *Service) SetRuntime(ctx context.Context, host RuntimeHost, handler func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler) {
	s.runtime = conversationRuntime{ctx: ctx, host: host, handler: handler, reap: make(chan struct{}, 1)}
	go s.runRetirements(ctx)
}

// The transaction that took the turn's inputs already chose its owner. Never
// resolve a profile again here, even on a reconnect after a profile edit.
func (s *Service) runtimeTarget(session store.Session, agentKey string, c store.Conversation) runtimeTarget {
	if c.Activation == (private.Activation{}) {
		return runtimeTarget{}
	}
	binding := private.Conversation{Session: session.ID, Room: session.Room, Agent: agentKey, Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}
	return runtimeTarget{generation: c.Generation, workspace: c.Workspace, serve: func(ctx context.Context, messages <-chan contract.BoxMessage) error {
		if s.runtime.host == nil || binding.Generation == "" {
			return errors.New("no provider runtime for this conversation")
		}
		if err := s.retireWorkers(ctx, session.ID, agentKey); err != nil {
			return err
		}
		fresh, err := s.store.ClaimWorker(ctx, binding)
		if err != nil {
			return err
		}
		attach := s.runtime.host.Serve
		if !fresh {
			attach = s.runtime.host.Resume
		}
		link, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		handler := s.runtime.handler(binding, messages, func() { cancel(providerhost.ErrDisconnected) })
		err = attach(link, c.Activation, session.ID, c.Generation, handler)
		if cause := context.Cause(link); cause != nil {
			return cause
		}
		if errors.Is(err, providerhost.ErrRuntimeLost) || errors.Is(err, providerhost.ErrRetirementUnconfirmed) {
			return errors.Join(err, s.providerGate.HoldActivation(ctx, binding.Activation, err.Error()))
		}
		return err
	}}
}

func staleConversation() *contract.Error {
	return &contract.Error{Code: contract.ErrConflict, Message: "the conversation or its compute workspace is no longer current"}
}

// currentConversation verifies even unpinned calls (hello, transcript and the
// message stream). A workspace replacement fences the old link before the next
// turn rebinds it, independently of the provider process lifetime.
func (s *Service) currentConversation(ctx context.Context, c private.Conversation) (store.Session, store.Conversation, *contract.Error) {
	session, open, err := s.store.OpenSession(ctx, c.Session)
	if err != nil {
		return session, store.Conversation{}, failure(err)
	}
	if !open || session.Room != c.Room || session.Closing {
		return session, store.Conversation{}, staleConversation()
	}
	current, err := s.store.SessionConversation(ctx, c.Session)
	if errors.Is(err, sql.ErrNoRows) {
		return session, current, staleConversation()
	}
	if err != nil {
		return session, current, failure(err)
	}
	if current.Generation != c.Generation || current.Activation != c.Activation || current.Workspace != c.Workspace {
		return session, current, staleConversation()
	}
	workspace, err := s.store.BoxWorkspace(ctx, session.Box)
	if errors.Is(err, sql.ErrNoRows) || err == nil && workspace != c.Workspace {
		return session, current, staleConversation()
	}
	if err != nil {
		return session, current, failure(err)
	}
	return session, current, nil
}

func (s *Service) CheckConversation(ctx context.Context, c private.Conversation, p private.Pin) *contract.Error {
	serves, err := s.store.ActivationServes(ctx, c.Activation)
	if err != nil {
		return failure(err)
	}
	if !serves {
		return &contract.Error{Code: contract.ErrConflict, Message: "activation_changed"}
	}
	if c.Agent != "" {
		return s.checkAgentConversation(ctx, c, p)
	}
	_, current, problem := s.currentConversation(ctx, c)
	if problem != nil {
		return problem
	}
	switch {
	case p.Output != "":
		err = s.store.CheckTurnConversation(ctx, c.Session, p.Output, c.Generation, c.Workspace)
	case p.Handoff != "":
		err = s.store.CheckHandoff(ctx, c.Session, c.Generation, p.Handoff)
	case p.Turn != "" || p.Delivery != 0:
		if p.Turn != "" && p.Turn != current.Turn {
			return staleConversation()
		}
		err = s.store.CheckConversation(ctx, c.Session, current.Turn, c.Generation, c.Workspace)
		if err == nil && p.Delivery != 0 {
			err = s.store.CheckTurnDelivery(ctx, c.Session, current.Turn, p.Delivery)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return staleConversation()
	}
	if err != nil {
		return failure(err)
	}
	return nil
}

func (s *Service) RuntimeHello(ctx context.Context, c private.Conversation) (contract.RuntimeHello, *contract.Error) {
	var hello contract.RuntimeHello
	if c.Agent != "" {
		return s.agentRuntimeHello(ctx, c)
	}
	session, current, problem := s.currentConversation(ctx, c)
	if problem != nil {
		return hello, problem
	}
	compute, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return hello, failure(err)
	}
	workdir := "/box/work"
	var repos []contract.BoxRepo
	if session.Repo != "" {
		workdir, err = box.RepoFolder(session.Repo)
		if err != nil {
			return hello, failure(err)
		}
		branches, err := s.store.SessionBranches(ctx, session.Repo, session.ID)
		if err != nil {
			return hello, failure(err)
		}
		repo := contract.BoxRepo{Name: session.Repo}
		if len(branches) == 0 {
			return hello, staleConversation()
		}
		repo.Branch = branches[0]
		repos = []contract.BoxRepo{repo}
	}
	vars, err := s.sessionPrompt(ctx, session, compute.Size, repos)
	if err != nil {
		return hello, failure(err)
	}
	servers, err := s.runtimeMCP(ctx, c)
	if err != nil {
		return hello, failure(err)
	}
	account, err := s.store.GitHubAccount(ctx, session.Room)
	if err != nil {
		return hello, failure(err)
	}
	github, discord := s.sessionTools(ctx, session.ID, account)
	return contract.RuntimeHello{MCP: servers, Session: session.ID, Generation: current.Generation, Harness: current.Harness, Model: current.Model, CompactTokens: current.CompactTokens,
		Instructions: prompt.Session(vars), ModelInstructions: prompt.ModelInstructions(current.Model), TextOnlyModels: s.profiles.TextOnlyModels(),
		Root: vars.Role == prompt.Root, Discord: discord, GitHub: github, SearchWeb: current.Harness == contract.HarnessAgy,
		Workdir: workdir}, nil
}

func (s *Service) RuntimeTurnOutput(ctx context.Context, c private.Conversation, out contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	if c.Agent != "" {
		return contract.TurnOutputResponse{}, forbidden()
	}
	session, err := s.store.Session(ctx, c.Session)
	if err != nil {
		return contract.TurnOutputResponse{}, failure(err)
	}
	// Idempotent settlement after a lost acknowledgment goes to EndTurn's
	// existing result comparison. Never ask a later turn for the earlier jobs.
	if session.Turn == out.Turn {
		jobs, host, err := s.computeJobs(ctx, c.Session, c.Workspace, out.Turn)
		if err != nil {
			return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "waiting for the compute job snapshot"}
		}
		out.Jobs, out.HostJobs, out.ShellJobs = jobs, host, len(jobs)
	}
	return s.TurnOutput(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}, out)
}

func (s *Service) RuntimeDeliveryDone(ctx context.Context, c private.Conversation, turn contract.TurnID, req contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
	var response contract.DeliveryDoneResponse
	if c.Agent != "" {
		return response, forbidden()
	}
	err := s.store.RuntimeDeliveryDone(ctx, c.Session, turn, c.Generation, c.Workspace, req.Delivery)
	if errors.Is(err, sql.ErrNoRows) {
		return response, staleConversation()
	}
	if err != nil {
		return response, failure(err)
	}
	return response, nil
}
