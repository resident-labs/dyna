package engine

import (
	"context"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// runtimeMCP names the room's MCP servers a runtime conversation may call, the ones the session's box starts for its own PiG:
// the enabled global and room add-ons, and the root-only ones for a root session alone. Only workflow writers share this
// grant. RuntimeHello lists them, and a room MCP call is
// executed only for a server in this list, read again for each call: the runtime never names a server it was not given.
func (s *Service) runtimeMCP(ctx context.Context, c private.Conversation) ([]string, error) {
	if c.Agent != "" {
		bound, err := s.store.AgentConversation(ctx, c.Session, c.Agent)
		if err != nil || bound.Generation != c.Generation || bound.ToolPolicy != "workflow" {
			return nil, err
		}
	}
	_, parent, err := s.store.SessionContextNames(ctx, c.Session)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, room := range []contract.RoomID{"", c.Room} {
		items, err := s.addons.List(room)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.Kind == contract.AddonMCP && !item.Disabled && (parent == "" || !item.RootOnly) && !slices.Contains(names, item.Name) {
				names = append(names, item.Name)
			}
		}
	}
	slices.Sort(names)
	return names, nil
}
