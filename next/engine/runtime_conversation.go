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
	case errors.Is(err, store.ErrConversationHeld):
		return &contract.Error{Code: contract.ErrConflict, Message: "activation_changed"}
	case errors.Is(err, sql.ErrNoRows):
		return staleConversation()
	}
	return failure(err)
}

func (s *Service) CheckConversation(ctx context.Context, c private.Conversation, p private.Pin) *contract.Error {
	_, _, problem := s.currentConversation(ctx, c, p)
	return problem
}

func (s *Service) RuntimeHello(ctx context.Context, c private.Conversation) (contract.RuntimeHello, *contract.Error) {
	var hello contract.RuntimeHello
	session, current, problem := s.currentConversation(ctx, c, private.Pin{})
	if problem != nil {
		return hello, problem
	}
	if c.Agent != "" {
		return s.agentRuntimeHello(ctx, c, current)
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
	session, _, problem := s.currentConversation(ctx, c, private.Pin{Output: out.Turn})
	if problem != nil {
		return contract.TurnOutputResponse{}, problem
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
	if problem := conversationProblem(s.store.RuntimeDeliveryDone(ctx, c, turn, req.Delivery)); problem != nil {
		return response, problem
	}
	return response, nil
}
