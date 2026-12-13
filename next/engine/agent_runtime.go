package engine

import (
	"context"
	"database/sql"
	"errors"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/store"
)

// An agent's turn is its own ID. In particular, the turn of the session that
// asked an advisor cannot be used to access that advisor's tools or model.
func (s *Service) checkAgentConversation(ctx context.Context, c private.Conversation, pin private.Pin) *contract.Error {
	if pin.Handoff != "" || pin.Output != "" || pin.Delivery != 0 {
		return forbidden()
	}
	_, problem := s.agentBinding(ctx, c, pin.Turn)
	return problem
}

func (s *Service) agentBinding(ctx context.Context, c private.Conversation, turn contract.TurnID) (store.Conversation, *contract.Error) {
	bound, err := s.store.AgentConversation(ctx, c.Session, c.Agent)
	if err == nil {
		if bound.Activation != c.Activation || bound.Generation != c.Generation || bound.Workspace != c.Workspace || turn != "" && turn != bound.Turn {
			return bound, forbidden()
		}
		err = s.store.CheckAgentConversation(ctx, c.Session, c.Agent, c.Generation, c.Workspace, contract.AgentID(bound.Turn))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return bound, &contract.Error{Code: contract.ErrConflict, Message: "the agent conversation is no longer active"}
	}
	if err != nil {
		return bound, failure(err)
	}
	return bound, nil
}

func (s *Service) agentRuntimeHello(ctx context.Context, c private.Conversation) (contract.RuntimeHello, *contract.Error) {
	var hello contract.RuntimeHello
	bound, problem := s.agentBinding(ctx, c, "")
	if problem != nil {
		return hello, problem
	}
	dir, err := s.store.AgentWorkdir(ctx, c.Session, contract.AgentID(bound.Turn))
	if err != nil {
		return hello, failure(err)
	}
	names, err := s.runtimeMCP(ctx, c)
	if err != nil {
		return hello, failure(err)
	}
	github := bound.ToolPolicy != "advisor" && s.githubTools != nil
	if github && s.githubAccounts != nil {
		account, err := s.store.GitHubAccount(ctx, c.Room)
		if err != nil {
			return hello, failure(err)
		}
		github = account.Login != "" || s.githubAccounts.DefaultToken != ""
	}
	return contract.RuntimeHello{Session: c.Session, Generation: c.Generation, Harness: bound.Harness, Model: bound.Model, Instructions: prompt.Core, ModelInstructions: prompt.ModelInstructions(bound.Model), TextOnlyModels: s.profiles.TextOnlyModels(), CompactTokens: bound.CompactTokens, GitHub: github, MCP: names, Workdir: dir, Agent: true}, nil
}

func (s *Service) agentToolScope(ctx context.Context, c private.Conversation, turn contract.TurnID) (contract.ToolScope, *contract.Error) {
	var scope contract.ToolScope
	if turn == "" {
		return scope, forbidden()
	}
	bound, problem := s.agentBinding(ctx, c, turn)
	if problem != nil {
		return scope, problem
	}
	dir, err := s.store.AgentWorkdir(ctx, c.Session, contract.AgentID(turn))
	if err != nil {
		return scope, failure(err)
	}
	scope = contract.ToolScope{Dir: dir, Worker: true, ReadOnly: bound.ToolPolicy != "workflow"}
	// The post tool requires a workflow attempt. An advisor never has one.
	if bound.ToolPolicy == "workflow" || bound.ToolPolicy == "workflow-read" {
		scope.Agent = contract.AgentID(turn)
	}
	return scope, nil
}
