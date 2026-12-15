package engine

import (
	"net/http"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestNotifyMCPRefreshReachesComputeBoxNotProviderWorker(t *testing.T) {
	s, room, _, _ := agySetup(t)
	s.now = time.Now
	ctx := t.Context()
	sid := startOn(t, s, room, "mcp-refresh", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	activateTestModel(t, s)
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute: %+v %v", hello, p)
	}
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage, 4), disconnect: make(chan struct{}), resumeError: make(chan error, 1)}
	s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	compute, problem := testChannel(t, s, ctx, caller)
	if problem != nil {
		t.Fatal(problem)
	}

	s.NotifyMCPRefresh(42)

	select {
	case m := <-compute:
		if got, ok := m.Body.(contract.MCPRefresh); !ok || got.Version != 42 {
			t.Fatalf("compute received %#v, want MCPRefresh{Version:42}", m.Body)
		}
	case m := <-host.messages:
		t.Fatalf("provider worker received compute-only message: %#v", m.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("compute box did not receive MCPRefresh")
	}
}
