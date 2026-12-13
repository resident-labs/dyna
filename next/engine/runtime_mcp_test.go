package engine

import (
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestRuntimeMCPIsTheBoxsGrant(t *testing.T) {
	s, room, worker, ctx, _ := setupAddons(t)
	var root contract.SessionID
	if err := s.store.Read().QueryRowContext(ctx, "SELECT parent FROM sessions WHERE id=?", worker.Session).Scan(&root); err != nil {
		t.Fatal(err)
	}
	for _, req := range []contract.MCPAddRequest{
		{Name: "global", URL: "https://example.com/mcp", Global: true},
		{Name: "public", Command: "server", Room: room},
		{Name: "private", Command: "server", Room: room, RootOnly: true},
		{Name: "off", Command: "server", Room: room},
	} {
		if _, problem := s.MCPAdd(ctx, ownerCaller, req); problem != nil {
			t.Fatal(req.Name, problem)
		}
	}
	if _, problem := s.AddonSetEnabled(ctx, ownerCaller, contract.AddonSetEnabledRequest{Kind: contract.AddonMCP, Name: "off", Room: room, Enabled: false}); problem != nil {
		t.Fatal(problem)
	}
	pig := private.Activation{Provider: contract.ProviderAnthropic, Account: "acct", Generation: 1}
	for _, tc := range []struct {
		name string
		c    private.Conversation
		want []string
	}{
		{"worker", private.Conversation{Session: worker.Session, Room: room, Activation: pig}, []string{"global", "public"}},
		{"root", private.Conversation{Session: root, Room: room, Activation: pig}, []string{"global", "private", "public"}},
		{"agy", private.Conversation{Session: root, Room: room, Activation: private.Activation{Provider: contract.ProviderAgy, Account: "a", Generation: 1}}, nil},
		{"agent", private.Conversation{Session: root, Room: room, Activation: pig, Agent: "advisor"}, nil},
	} {
		got, err := s.runtimeMCP(ctx, tc.c)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
