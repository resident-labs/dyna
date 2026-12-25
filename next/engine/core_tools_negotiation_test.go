package engine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	if !strings.Contains(first.Instructions, "dyna web QUERY") {
		t.Fatalf("cold-start core TurnStart missing dyna web QUERY:\n%s", first.Instructions)
	}

	// Settle turn 1 so the worker is warm and idle for turn 2.
	if _, p := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{
		Turn: first.Turn, Outcome: contract.TurnCompleted, Final: "done-1",
	}); p != nil {
		t.Fatalf("settle turn 1: %v", p)
	}

	// Simulate compute readiness loss (e.g. gh temporarily unavailable)
	// while the live core worker is still attached.
	session, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "recovery-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sockets := api.NewSockets(server, dir, uint32(os.Getuid()), nil)
	defer sockets.Close()
	if err := sockets.AddBox(session.Box, sid, room); err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "boxes", string(session.Box)+".sock"))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	failed, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel?binary=bin2", nil)
	failed.Header.Set(contract.ComputeWorkspaceHeader, "compute")
	failed.Header.Set(contract.ComputeFailureHeader, url.QueryEscape("missing gh"))
	stream, err := client.Do(failed)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	key := stream.Header.Get(contract.ComputeRecoveryHeader)
	if stream.StatusCode != http.StatusOK || key == "" {
		t.Fatalf("reconnect %d: %q", stream.StatusCode, key)
	}
	report := func(key string, want int) {
		t.Helper()
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/v1/box/channel/ready", nil)
		request.Header.Set(contract.ComputeRecoveryHeader, key)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("recovery receipt status: %d (want %d)", response.StatusCode, want)
		}
	}
	report("another-channel", http.StatusConflict)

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
	// A previous channel can already have assigned this input. Model that
	// final write racing the reconnect. Recovery must retry the same turn.
	event, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	event.Time = event.Time.Add(time.Second)
	assigned, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "held", event, false, false, "")
	if err != nil || assigned.Turn != "held" {
		t.Fatalf("assigned turn: %+v %v", assigned, err)
	}
	report(key, http.StatusNoContent)
	report(key, http.StatusConflict)
	var second contract.TurnStart
	select {
	case second = <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("expected queued TurnStart after compute readiness returned")
	}
	seen := false
	for _, input := range second.Inputs {
		if strings.Contains(input.Text, "missing gh") {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("recovery notice absent: %+v", second.Inputs)
	}
	if second.Turn != assigned.Turn || second.Turn == first.Turn {
		t.Fatalf("recovered turn = %q (first=%q)", second.Turn, first.Turn)
	}
	if strings.Contains(second.Instructions, "Boxes have no gh") || !strings.Contains(second.Instructions, "dyna web QUERY") {
		t.Fatalf("recovered core TurnStart has wrong instructions:\n%s", second.Instructions)
	}
}

func TestRetiredMountFailureEndsOldAgent(t *testing.T) {
	s, room, _, _ := agySetup(t)
	ctx := t.Context()
	sid := startOn(t, s, room, "retired-mount", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
		t.Fatal(p)
	}
	s.binary = "current"
	broken := contract.WithComputeFailure(ctx, "compute", "missing /run/dyna/mcpfs/mcpfs.sock", nil)
	if _, p := s.BoxChannel(broken, caller, "prior"); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("retired mount accepted: %v", p)
	}
	if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "prior"); p != nil {
		t.Fatalf("healthy old box refused: %v", p)
	}
}
