package engine

import (
	"context"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func (s *Service) agentToolScope(ctx context.Context, c private.Conversation, turn contract.TurnID) (contract.ToolScope, *contract.Error) {
	var scope contract.ToolScope
	if turn == "" {
		return scope, forbidden()
	}
	_, bound, problem := s.currentConversation(ctx, c, private.Pin{Turn: turn})
	if problem != nil {
		return scope, problem
	}
	tools := contract.AgentReadOnlyTools
	if bound.ToolPolicy == "workflow" {
		tools = contract.AgentTools
	}
	return contract.ToolScope{Dir: bound.AgentDir, Worker: true, Agent: contract.AgentID(turn), Tools: tools}, nil
}
