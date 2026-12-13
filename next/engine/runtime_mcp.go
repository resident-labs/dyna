package engine

import (
	"context"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// RuntimeMCP is runtimeMCP for the conversation stream, which checks every room MCP call against it.
func (s *Service) RuntimeMCP(ctx context.Context, c private.Conversation) ([]string, *contract.Error) {
	names, err := s.runtimeMCP(ctx, c)
	if err != nil {
		return nil, failure(err)
	}
	return names, nil
}

// runtimeMCP names the room's MCP servers a runtime conversation may call, the ones the session's box starts for its own PiG:
// the enabled global and room add-ons, and the root-only ones for a root session alone. agy's servers are Dyna's own, and an
// in-box agent's conversation takes none until its own policy grants them. The runtime never names a server it was not given.
func (s *Service) runtimeMCP(ctx context.Context, c private.Conversation) ([]string, error) {
	if c.Agent != "" || c.Activation.Provider == contract.ProviderAgy {
		return nil, nil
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
