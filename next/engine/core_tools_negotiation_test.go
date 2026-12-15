package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
)

func TestColdStartHandoffAndReadyToUnreadyComputeCut(t *testing.T) {
	s, room, _, _ := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "handoff-ready-cut", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	_ = activateTestModel(t, s)
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}

	server := api.New(newBoxService(s), nil)
	server.SetConversations(s)
	host := &switchHost{fakeRuntimes: fakeRuntimes{names: map[contract.AccountProvider]private.Activation{}}, links: make(chan switchLink, 4)}
	s.SetRuntime(ctx, ctx, host, server.Conversation)

	// Connect compute WITH positive core readiness before waking the session.
	if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "bin1"); p != nil {
		t.Fatal(p)
	}

	// Start without a worker or a prior session.
	wakeSession(t, s, ctx, room, sid)
	var link switchLink
	select {
	case link = <-host.links:
	case <-time.After(5 * time.Second):
		t.Fatal("expected initial runtime link")
	}

	// Keep ONE persistent GET /v1/box/channel stream open (like a real live core worker).
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel", nil)

	resp, err := link.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cold-start core channel status = %d, want 200", resp.StatusCode)
	}
	starts := make(chan contract.TurnStart, 4)
	go func() {
		dec := json.NewDecoder(resp.Body)
		for {
			var m contract.BoxMessage
			if err := dec.Decode(&m); err != nil {
				return
			}
			if st, ok := m.Body.(contract.TurnStart); ok {
				starts <- st
			}
		}
	}()

	// The first dispatch carries the sandbox instructions.
	var first contract.TurnStart
	select {
	case first = <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("expected cold-start TurnStart")
	}
	for _, forbidden := range []string{"Boxes have no gh", "tool_search", "mcp__github__", "call_mcp_tool"} {
		if strings.Contains(first.Instructions, forbidden) {
			t.Fatalf("cold-start core TurnStart leaked %q:\n%s", forbidden, first.Instructions)
		}
	}
	if !strings.Contains(first.Instructions, "/box/mcp") {
		t.Fatalf("cold-start core TurnStart missing /box/mcp:\n%s", first.Instructions)
	}

	// Settle turn 1 so the worker is warm and idle for turn 2.
	if _, p := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{
		Turn: first.Turn, Outcome: contract.TurnCompleted, Final: "done-1",
	}); p != nil {
		t.Fatalf("settle turn 1: %v", p)
	}

	// Simulate compute readiness loss (e.g. box replaced onto host without usable FUSE)
	// while the live core worker is still attached.
	if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, false), caller, "bin2"); p != nil {
		t.Fatal(p)
	}

	// Queue turn 2 while compute is unready.
	wakeSession(t, s, ctx, room, sid)

	// The live worker must not receive turn 2 while compute is unready.
	select {
	case leaked := <-starts:
		t.Fatalf("unready compute dispatched TurnStart %q to live core worker", leaked.Turn)
	case <-time.After(350 * time.Millisecond):
	}
	if s.WorkspaceReady(sid) {
		t.Fatal("missing readiness was accepted")
	}
	if pending, err := s.store.Session(ctx, sid); err != nil || pending.Turn != "" {
		t.Fatalf("unready channel claimed another turn: %q %v", pending.Turn, err)
	}
	// Recovery: compute regains readiness -> same live core worker receives queued turn 2 cleanly
	// with core instructions and zero lost/duplicated input.
	if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "bin3"); p != nil {
		t.Fatal(p)
	}
	var second contract.TurnStart
	select {
	case second = <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("expected queued TurnStart after compute readiness returned")
	}
	if second.Turn == "" || second.Turn == first.Turn {
		t.Fatalf("recovered turn = %q (first=%q)", second.Turn, first.Turn)
	}
	if strings.Contains(second.Instructions, "Boxes have no gh") || !strings.Contains(second.Instructions, "/box/mcp") {
		t.Fatalf("recovered core TurnStart has wrong instructions:\n%s", second.Instructions)
	}
}
