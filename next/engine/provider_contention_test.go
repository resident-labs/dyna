package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

func openAIContentionRig(t *testing.T, quota bool) *gateRig {
	t.Helper()
	r := newGateRig(t, `{
  "opus":{"provider":"openai","model":"gpt","allowedModels":["gpt"],"thinking":"high"},
  "glm":{"provider":"openai","model":"glm-5.3","allowedModels":["glm-5.3"],"thinking":"high"}
}`)
	var credentials []model.Credential
	for _, id := range []string{"first", "second"} {
		if err := r.st.SaveProxyAuth(r.ctx, store.ProxyAuth{ID: id, Provider: "codex", Record: []byte("{}")}, true); err != nil {
			t.Fatal(err)
		}
		if err := r.st.BindAccount(r.ctx, contract.AccountID(id), id, contract.ProviderOpenAI, id); err != nil {
			t.Fatal(err)
		}
		credentials = append(credentials, model.Credential{ID: id, Index: id, State: model.CredentialConnected, Models: []string{"gpt"}})
	}
	r.actions.credentials = func(context.Context) ([]model.Credential, error) { return slices.Clone(credentials), nil }
	if _, p := r.activate("first"); p != nil {
		t.Fatal(p)
	}
	if quota {
		// The subtest name and CI's TMPDIR can exceed the Unix socket path limit.
		sockDir, err := os.MkdirTemp("/tmp", "dyna-proxy-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(sockDir) })
		proxy, err := model.NewProxy(sockDir, t.TempDir(), "fixture")
		if err != nil {
			t.Fatal(err)
		}
		server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/v8/management/routing/status" {
				t.Errorf("unexpected proxy request %s", req.URL.Path)
			}
			_, _ = w.Write([]byte(`{"providers":{"codex":[{"auth_index":"second","rank":1}]}}`))
		})}
		go func() { _ = server.Serve(proxy.Listener) }()
		t.Cleanup(func() { _ = server.Close() })
		r.actions.quotas = proxy.Quotas("fixture", r.st, time.Now)
		credentials[0].PauseReason = "quota_reached"
	}
	return r
}

// The supervisor owns inspection retries. At the engine boundary the old
// runtime has stopped and Start hasn't yet proved the replacement usable.
func TestProviderContentionQueuesWorkOnce(t *testing.T) {
	for _, tc := range []struct {
		name                string
		agy, quota, exhaust bool
	}{
		{name: "OpenAI/quota", quota: true},
		{name: "OpenAI/quota-retry", quota: true, exhaust: true},
		{name: "OpenAI/manual-retry", exhaust: true},
		{name: "AGY/quota-retry", agy: true, quota: true, exhaust: true},
		{name: "AGY/manual", agy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r *gateRig
			target := contract.AccountID("second")
			if tc.agy {
				rig, _, binary, _ := agyQuotaRig(t)
				r = rig
				target = "agy_other"
				if tc.quota {
					writeFile(t, binary+".source.spent", "")
					failACPQuota(t, r, contract.HarnessAgy)
				} else {
					sqlExec(t, r.st, "UPDATE sessions SET profile='gem' WHERE id='s1'")
				}
			} else {
				r = openAIContentionRig(t, tc.quota)
			}
			if !tc.agy || !tc.quota {
				if err := r.st.NoteBoxHello(r.ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
					t.Fatal(err)
				}
			}
			s := r.actions.service
			host := r.runtimes
			old := host.started[0]
			waiting, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			host.failStart = tc.exhaust
			host.probe = func(call string) {
				if call == "start "+string(target) {
					close(waiting)
					<-release
				}
			}
			done := make(chan error, 1)
			go func() {
				if tc.quota {
					done <- r.actions.checkQuota(r.ctx)
					return
				}
				if _, p := r.activate(target); p != nil {
					done <- errors.New(p.Message)
					return
				}
				done <- nil
			}()
			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("switch skipped replacement: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("switch never reached replacement")
			}
			r.postForDispatch("queued")
			assertClosed := func(state contract.ProviderSwitchState) {
				t.Helper()
				snap, err := r.st.ProviderActivations(r.ctx)
				if err != nil {
					t.Fatal(err)
				}
				row := snap.Providers[old.Provider]
				if row.State != state || row.Serving() || row.Attempt.Account != target || len(host.names) != 0 {
					t.Fatalf("route during contention: %+v, runtimes %v", row, host.names)
				}
				if d := r.dispatchRefresh("s1", "early", false, ""); d.Turn != "" || len(d.Inputs) != 0 {
					t.Fatalf("took queued work: %+v", d)
				}
				if rows(t, r.st, `SELECT count(*) FROM deliveries JOIN events USING(seq) WHERE events.id='queued' AND to_id='s1' AND state='pending'`) != 1 {
					t.Fatal("queued delivery did not remain pending")
				}
			}
			assertClosed(contract.ProviderSwitching)
			unblock()
			err := <-done
			host.probe = nil
			if tc.exhaust {
				if err == nil {
					t.Fatal("published failed replacement")
				}
				assertClosed(contract.ProviderHeld)
				host.failStart = false
				if _, p := r.activate(target); p != nil {
					t.Fatal(p)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			next := host.names[old.Provider]
			if next.Account != target || next.Generation <= old.Generation || !slices.Equal(host.started, []private.Activation{old, next}) {
				t.Fatalf("runtime order: %v, calls %v", host.started, host.calls)
			}
			d := r.dispatchRefresh("s1", "resume", false, "")
			want := 1
			if tc.agy && tc.quota {
				want++ // also the parked input from the quota denial
			}
			if d.Turn != "resume" || len(d.Inputs) != want || d.Conversation.Activation != next {
				t.Fatalf("resume: %+v", d)
			}
			c := private.Conversation{Session: "s1", Room: "r", Workspace: d.Conversation.Workspace, Generation: d.Conversation.Generation, Activation: next, Model: d.Conversation.Model}
			for _, input := range d.Inputs {
				if err := r.st.RuntimeDeliveryDone(r.ctx, c, d.Turn, input.Seq); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			req := contract.ToolRequest{Turn: d.Turn, Call: "post-1", Tool: "post"}
			invoke := func() ([]byte, *contract.Error) { calls++; return nil, nil }
			if _, p := s.RuntimeTool(r.ctx, c, req, invoke); p != nil {
				t.Fatal(p)
			}
			if replay := r.dispatchRefresh("s1", "replay", true, ""); replay.Turn != d.Turn {
				t.Fatalf("second turn on reconnect: %+v", replay)
			}
			if _, p := s.RuntimeTool(r.ctx, c, req, invoke); p == nil || p.Code != contract.ErrStale || calls != 1 {
				t.Fatalf("replayed tool: calls=%d problem=%v", calls, p)
			}
			end, err := s.engineEvent("r", contract.TurnEnded{Session: "s1", Turn: d.Turn, Outcome: contract.TurnCompleted})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.st.EndTurn(r.ctx, "s1", contract.TurnOutputRequest{Turn: d.Turn, Outcome: contract.TurnCompleted}, end); err != nil {
				t.Fatal(err)
			}
			if again := r.dispatchRefresh("s1", "again", false, ""); again.Turn != "" || len(again.Inputs) != 0 {
				t.Fatalf("duplicate work: %+v", again)
			}
		})
	}
}
