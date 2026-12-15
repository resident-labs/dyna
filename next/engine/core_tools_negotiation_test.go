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
	"github.com/resident-labs/dyna/engine/store"
)

func TestDualModeNegotiationAndReconnect(t *testing.T) {
	s, room, _, _ := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "dual-mode", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	activation := activateTestModel(t, s)
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage, 4), disconnect: make(chan struct{}), resumeError: make(chan error, 1)}
	var bound private.Conversation
	s.SetRuntime(ctx, ctx, host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		bound = c
		return fixtureStream{messages: m, lost: lost}
	})

	// 1. Connect compute WITHOUT positive core readiness -> capable worker MUST get legacy mode.
	chLegacy, problem := s.BoxChannel(ctx, caller, "bin1")
	if problem != nil {
		t.Fatal(problem)
	}
	_ = chLegacy
	wakeSession(t, s, ctx, room, sid)
	select {
	case <-host.messages:
	case <-time.After(5 * time.Second):
		t.Fatal("expected initial TurnStart")
	}
	_, currentBefore, problem := s.currentConversation(ctx, bound, private.Pin{})
	if problem != nil || currentBefore.ToolPolicy != "dyna-v1" {
		t.Fatalf("ToolPolicy before = %q (%v), want dyna-v1", currentBefore.ToolPolicy, problem)
	}

	helloUnready, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "legacy,core"), bound)
	if problem != nil {
		t.Fatalf("RuntimeHello unready compute: %v", problem)
	}
	if helloUnready.ToolMode != contract.ToolModeLegacy {
		t.Fatalf("unready compute negotiated %q, want legacy", helloUnready.ToolMode)
	}

	// 2. Reconnect compute WITH positive core readiness.
	chCore, problem := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "bin2")
	if problem != nil {
		t.Fatal(problem)
	}
	_ = chCore

	// 2a. Legacy worker (absent X-Dyna-Tool-Modes) MUST get legacy mode (never 409).
	helloOldWorker, problem := s.RuntimeHello(ctx, bound)
	if problem != nil {
		t.Fatalf("RuntimeHello legacy worker: %v", problem)
	}
	if helloOldWorker.ToolMode != contract.ToolModeLegacy {
		t.Fatalf("legacy worker negotiated %q, want legacy", helloOldWorker.ToolMode)
	}

	// 2b. Capable worker + ready compute -> MUST negotiate core mode with core prompt & no legacy MCP menus.
	helloCore, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "legacy,core"), bound)
	if problem != nil {
		t.Fatalf("RuntimeHello core worker: %v", problem)
	}
	if helloCore.ToolMode != contract.ToolModeCore {
		t.Fatalf("capable worker + ready compute negotiated %q, want core", helloCore.ToolMode)
	}
	if len(helloCore.MCP) != 0 || helloCore.GitHub || helloCore.Discord {
		t.Fatalf("core hello leaked legacy menus: mcp=%v github=%v discord=%v", helloCore.MCP, helloCore.GitHub, helloCore.Discord)
	}
	if !strings.Contains(helloCore.Instructions, "/box/mcp") || strings.Contains(helloCore.Instructions, "Boxes have no gh") {
		t.Fatalf("core hello instructions not core-mode:\n%s", helloCore.Instructions)
	}

	// 2c. Reopened legacy HOME (advertises ONLY "legacy") stays legacy even when compute is core-ready.
	helloPinnedLegacy, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "legacy"), bound)
	if problem != nil || helloPinnedLegacy.ToolMode != contract.ToolModeLegacy {
		t.Fatalf("pinned legacy reopen negotiated %q (%v), want legacy", helloPinnedLegacy.ToolMode, problem)
	}

	// 2d. Reopened core HOME (advertises ONLY "core") stays core when ready, and is refused (never flipped to legacy)
	// when DYNA_DISABLE_CORE_TOOLS=1 or compute readiness is missing.
	helloPinnedCore, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "core"), bound)
	if problem != nil || helloPinnedCore.ToolMode != contract.ToolModeCore {
		t.Fatalf("pinned core reopen negotiated %q (%v), want core", helloPinnedCore.ToolMode, problem)
	}

	// 3. Rollback floor toggle DYNA_DISABLE_CORE_TOOLS=1 forces legacy on fresh hellos,
	// refuses reopening a pinned core-only HOME (instead of flipping it to legacy), and
	// ReportWorkerToolMode preserves an already-connected live worker's reported mode.
	t.Setenv("DYNA_DISABLE_CORE_TOOLS", "1")
	helloDisabled, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "legacy,core"), bound)
	if problem != nil || helloDisabled.ToolMode != contract.ToolModeLegacy {
		t.Fatalf("DYNA_DISABLE_CORE_TOOLS=1 negotiated %q (%v), want legacy", helloDisabled.ToolMode, problem)
	}
	if _, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "core"), bound); problem == nil || problem.Code != contract.ErrUnavailable {
		t.Fatalf("pinned core reopen while disabled = %v, want ErrUnavailable refusal", problem)
	}
	s.ReportWorkerToolMode(bound, contract.ToolModeCore)
	handle, ok := s.lookupSession(sid)
	if !ok {
		t.Fatal("session missing")
	}
	gotMode := handle.Runtime().ToolMode()
	handle.Unlock()
	if gotMode != contract.ToolModeCore {
		t.Fatalf("reported live worker mode = %q, want core", gotMode)
	}
	_, currentAfter, problem := s.currentConversation(ctx, bound, private.Pin{})
	if problem != nil || bound.Activation != activation || currentAfter.ToolPolicy != "dyna-v1" || currentAfter.Generation != currentBefore.Generation {
		t.Fatalf("binding mutated: before=%+v after=%+v problem=%v", currentBefore, currentAfter, problem)
	}
}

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

	// Cold start: wakeSession queues TurnStart in stream.go BEFORE the worker has sent hello/mode.
	wakeSession(t, s, ctx, room, sid)
	var link switchLink
	select {
	case link = <-host.links:
	case <-time.After(5 * time.Second):
		t.Fatal("expected initial runtime link")
	}

	// Keep ONE persistent GET /v1/box/channel stream open (like a real live core worker).
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel", nil)
	req.Header.Set(contract.ToolModeHeader, string(contract.ToolModeCore))
	resp, err := link.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cold-start core channel status = %d, want 200", resp.StatusCode)
	}
	starts := make(chan contract.TurnStart, 4)
	steers := make(chan contract.TurnSteer, 4)
	go func() {
		dec := json.NewDecoder(resp.Body)
		for {
			var m contract.BoxMessage
			if err := dec.Decode(&m); err != nil {
				return
			}
			switch b := m.Body.(type) {
			case contract.TurnStart:
				starts <- b
			case contract.TurnSteer:
				steers <- b
			}
		}
	}()

	// PrepareRuntimeStart must render fresh core instructions at GET handoff (no "Boxes have no gh", no AgyTools/tool_search).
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

	// Queue turn 2 AND a matching steer while compute is unready.
	wakeSession(t, s, ctx, room, sid)
	wakeSession(t, s, ctx, room, sid)

	// Live core worker MUST NOT receive turn 2 or its matching steer while compute is unready,
	// and MUST NOT be relabeled legacy.
	select {
	case leaked := <-starts:
		t.Fatalf("unready compute dispatched TurnStart %q to live core worker", leaked.Turn)
	case leakedSteer := <-steers:
		t.Fatalf("unready compute dispatched TurnSteer %q without admitted TurnStart", leakedSteer.Turn)
	case <-time.After(350 * time.Millisecond):
	}
	handle, ok := s.lookupSession(sid)
	if !ok {
		t.Fatal("session missing")
	}
	modeDuringLoss := handle.Runtime().ToolMode()
	handle.Unlock()
	if modeDuringLoss != contract.ToolModeCore {
		t.Fatalf("live core worker was relabeled to %q during readiness loss", modeDuringLoss)
	}

	// Recovery: compute regains readiness -> same live core worker receives queued turn 2 cleanly
	// once with core instructions and zero lost/duplicated input.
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

func TestCoreRuntimeHelloWorkflowReadGitHubGrantAndPersistentAgentReadinessGate(t *testing.T) {
	r := newWF2Rig(t)
	r.s.SetGitHubTools(http.NotFoundHandler())
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	if _, p := r.s.MCPAdd(r.ctx, owner, contract.MCPAddRequest{Name: "docs", URL: "http://127.0.0.1:9/mcp", Room: r.room}); p != nil {
		t.Fatalf("MCPAdd docs: %v", p)
	}
	r.agentWorkspace(r.child, "box", "")
	activation := activateTestModel(t, r.s, crewFastModel, crewDeepModel)
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.channel.SetComputeCoreReady(true)
	run := r.run(wf2OneShot).Run
	binding := store.Admission{Revision: snapshot.Revision, Profile: "fast", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: crewFastModel}, Activation: activation}

	// 1. Read-only workflow agent (workflow-read) keeps read-only GitHub grant and gets no add-ons.
	roStarted := r.nodeStart(run, "ro-node", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Name = "reader"
		req.Grant = &contract.Workflow2AgentGrant{ReadOnly: true, Cwd: "/tmp/test"}
	})
	roTurn := contract.AgentTurn{ID: roStarted.Agent, Name: "reader", Run: run, Node: "ro-node", Tools: contract.AgentReadOnlyTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}
	roConv, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: "box", Turn: roTurn}, "gen-ro", binding, contract.HarnessPig, 0)
	if err != nil {
		t.Fatalf("DispatchAgent ro: %v", err)
	}
	roTarget := private.Conversation{Session: r.child, Room: r.room, Agent: roTurn.Key(), Generation: roConv.Generation, Workspace: roConv.Workspace, Activation: roConv.Activation, Model: roConv.Model}
	coreCtx := contract.WithWorkerToolModes(r.ctx, "legacy,core")
	roHello, problem := r.s.RuntimeHello(coreCtx, roTarget)
	if problem != nil {
		t.Fatalf("RuntimeHello workflow-read: %v", problem)
	}
	if roHello.ToolMode != contract.ToolModeCore || !roHello.GitHub || len(roHello.MCP) != 0 {
		t.Fatalf("workflow-read core hello = {mode:%q github:%v mcp:%v}, want {core true []}", roHello.ToolMode, roHello.GitHub, roHello.MCP)
	}

	// 2. Writable workflow agent (workflow) gets core mode with GitHub: false and MCP: nil.
	rwStarted := r.nodeStart(run, "rw-node", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Name = "writer"
		req.Grant = &contract.Workflow2AgentGrant{ReadOnly: false, Cwd: "/tmp/test"}
	})
	rwTurn := contract.AgentTurn{ID: rwStarted.Agent, Name: "writer", Run: run, Node: "rw-node", Tools: contract.AgentTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}
	rwConv, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: "box", Turn: rwTurn}, "gen-rw", binding, contract.HarnessPig, 0)
	if err != nil {
		t.Fatalf("DispatchAgent rw: %v", err)
	}
	rwTarget := private.Conversation{Session: r.child, Room: r.room, Agent: rwTurn.Key(), Generation: rwConv.Generation, Workspace: rwConv.Workspace, Activation: rwConv.Activation, Model: rwConv.Model}
	rwHello, problem := r.s.RuntimeHello(coreCtx, rwTarget)
	if problem != nil {
		t.Fatalf("RuntimeHello workflow: %v", problem)
	}
	if rwHello.ToolMode != contract.ToolModeCore || rwHello.GitHub || len(rwHello.MCP) != 0 {
		t.Fatalf("workflow core hello = {mode:%q github:%v mcp:%v}, want {core false []}", rwHello.ToolMode, rwHello.GitHub, rwHello.MCP)
	}

	// 3. Persistent warm core workflow agent refuses a new attempt when compute drops readiness
	// before committing DispatchAgent, and succeeds again once readiness returns.
	r.joinAgentCompute(r.ctx, contract.AgentEndedRequest{ID: rwStarted.Agent, Outcome: contract.TurnCompleted}, "box")
	r.nodeEnd(run, "rw-node", contract.Workflow2NodeDone, `"ok"`)
	r.channel.SetComputeCoreReady(false)
	rw2Started := r.nodeStart(run, "rw-node-2", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Name = "writer"
		req.Grant = &contract.Workflow2AgentGrant{ReadOnly: false, Cwd: "/tmp/test"}
	})
	rw2Turn := contract.AgentTurn{ID: rw2Started.Agent, Name: "writer", Run: run, Node: "rw-node-2", Tools: contract.AgentTools, Post: true, Persist: true, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}}
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	if _, p := r.s.admitAgent(r.ctx, session, contract.AgentDispatchRequest{Workspace: "box", Turn: rw2Turn}, "gen-rw-2"); p == nil || p.Code != contract.ErrUnavailable {
		t.Fatalf("persistent core agent admit while unready = %v, want ErrUnavailable", p)
	}
	r.channel.SetComputeCoreReady(true)
	if _, p := r.s.admitAgent(r.ctx, session, contract.AgentDispatchRequest{Workspace: "box", Turn: rw2Turn}, "gen-rw-2"); p != nil {
		t.Fatalf("persistent core agent admit after readiness returned: %v", p)
	}
}
