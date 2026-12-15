package engine

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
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

	// 3. Rollback floor toggle DYNA_DISABLE_CORE_TOOLS=1 forces legacy on new hellos while
	// ReportWorkerToolMode preserves an already-connected live worker's reported mode.
	t.Setenv("DYNA_DISABLE_CORE_TOOLS", "1")
	helloDisabled, problem := s.RuntimeHello(contract.WithWorkerToolModes(ctx, "legacy,core"), bound)
	if problem != nil || helloDisabled.ToolMode != contract.ToolModeLegacy {
		t.Fatalf("DYNA_DISABLE_CORE_TOOLS=1 negotiated %q (%v), want legacy", helloDisabled.ToolMode, problem)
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
