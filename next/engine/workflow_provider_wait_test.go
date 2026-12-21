package engine

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

func TestWorkflowNamedAgentWaitsThroughRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, old, turn := agyAgentRig(t)
		session, err := r.st.Session(r.ctx, r.child)
		if err != nil {
			t.Fatal(err)
		}
		req := contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}
		first, p := r.s.admitAgent(r.ctx, session, req, "original")
		if p != nil {
			t.Fatal(p)
		}
		binding := r.s.runtimeTarget(session, turn.Key(), first).binding
		if claim, err := r.st.ClaimWorker(r.ctx, binding, first.Turn); err != nil || !claim.Fresh {
			t.Fatal(claim, err)
		}
		if n, err := r.st.ProviderWork(r.ctx, old.Provider); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		target := private.AccountBinding{Account: contract.Account{ID: old.Account, Provider: old.Provider}}
		if _, _, err := r.st.BeginProviderRefresh(r.ctx, target, 0, &store.RefreshPlan{}, r.now()); err != store.ErrRefreshBusy {
			t.Fatalf("refresh after dispatch: %v", err)
		}
		r.joinAgentCompute(r.ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted}, "ws")
		r.nodeEnd(turn.Run, turn.Node, contract.Workflow2NodeDone, `"ok"`)
		// The next node is registered and has a grant, but it has not dispatched.
		req.Turn.Node = "again"
		req.Turn.ID = r.nodeStart(turn.Run, req.Turn.Node, contract.Workflow2Agent, func(n *contract.Workflow2NodeStartRequest) {
			n.Name, n.Profile = turn.Name, turn.Profile.Name
			n.Grant = &contract.Workflow2AgentGrant{Cwd: turn.Dir, ReadOnly: true}
		}).Agent
		snapshot, err := r.st.ProviderActivations(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var plan store.RefreshPlan
		if _, _, err := r.st.BeginProviderRefresh(r.ctx, target, 0, &plan, r.now()); err != nil || len(plan.Workers) != 1 {
			t.Fatal(plan, err)
		}
		plan.Present = plan.Workers
		_, next, err := r.st.BeginProviderRefresh(r.ctx, target, old.Generation, &plan, r.now())
		if err != nil {
			t.Fatal(err)
		}
		// A dispatch that took the old admission before the refresh cannot
		// commit it once the replacement is in progress.
		stale := store.Admission{Activation: old, Revision: snapshot.Revision, Model: first.Model, Profile: turn.Profile.Name}
		if _, err := r.st.DispatchAgent(r.ctx, r.child, req, "stale", stale, first.Harness, first.CompactTokens, r.now()); err != store.ErrAdmissionStale {
			t.Fatalf("dispatch raced past the refresh: %v", err)
		}
		done := make(chan struct{})
		var resumed store.Conversation
		go func() {
			defer close(done)
			resumed, p = r.s.admitAgent(r.ctx, session, req, "unexpected")
		}()
		// New runs share the wakeup with agents in existing runs.
		started := make(chan *contract.Error, 1)
		go func() {
			_, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: agyAgentScript})
			started <- problem
		}()
		synctest.Wait()
		select {
		case problem := <-started:
			t.Fatal("new run returned before publication", problem)
		case <-done:
			t.Fatal("dispatch returned before publication", resumed, p)
		default:
		}
		transfer, err := r.st.RefreshTransfer(r.ctx, old)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.st.ProviderRuntimeStopped(r.ctx, old, r.now()); err != nil {
			t.Fatal(err)
		}
		if err := r.st.ProviderRuntimeStarting(r.ctx, next, r.now()); err != nil {
			t.Fatal(err)
		}
		if err := r.st.PublishProviderReplacement(r.ctx, next, transfer, r.now()); err != nil {
			t.Fatal(err)
		}
		if problem := <-started; problem != nil {
			t.Fatal(problem)
		}
		<-done
		if p != nil || resumed.Generation != first.Generation || resumed.Activation != next || resumed.Recovery != "" {
			t.Fatal(resumed, p)
		}
		binding.Activation = next
		if claim, err := r.st.ClaimWorker(r.ctx, binding, resumed.Turn); err != nil || claim.Fresh {
			t.Fatal(claim, err)
		}
	})
}

func TestWorkflowAgentStopsWaitingForSwitch(t *testing.T) {
	for _, reason := range []string{"hold", "abandon", "shutdown"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, old, turn := agyAgentRig(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r.s.runtime.ctx, r.s.runtime.links = ctx, t.Context()
				_, attempt, err := r.st.BeginLostRuntimeSwitch(r.ctx, old, r.now())
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan *contract.Error, 1)
				go func() {
					_, p := r.s.AgentDispatch(r.ctx, r.owner, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn})
					done <- p
				}()
				synctest.Wait()
				if len(done) != 0 || r.s.relays.relay(turn.ID) == nil {
					t.Fatal("agent did not wait for switch")
				}
				switch reason {
				case "hold":
					if err := r.st.HoldProviderSwitch(r.ctx, attempt, "failed", r.now()); err != nil {
						t.Fatal(err)
					}
				case "abandon":
					if _, p := r.s.AgentEnded(r.ctx, r.owner, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnFailed, Abandoned: true}); p != nil {
						t.Fatal(p)
					}
				case "shutdown":
					cancel()
				}
				if p := <-done; p == nil || reason == "hold" && p.Code != contract.ErrUnavailable {
					t.Fatal(p)
				}
				if _, err := r.st.AgentConversation(r.ctx, r.child, turn.Key()); err != store.ErrNotFound {
					t.Fatal("unexpected binding", err)
				}
			})
		})
	}
}

func TestWorkflowRunWaitsForDrainingProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, old, turn := agyAgentRig(t)
		_, next, err := r.st.BeginProviderSwitch(r.ctx, store.LegacyRoutes{}, old.Provider, old.Account, r.now())
		if err != nil {
			t.Fatal(err)
		}
		// Node registration does not start a worker. Counting it would make the
		// provider drain wait on a node waiting for the provider itself.
		if n, err := r.st.ProviderWork(r.ctx, old.Provider); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		done := make(chan *contract.Error, 1)
		go func() {
			_, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Continue: turn.Run, Script: agyAgentScript + "\n// edit"})
			done <- p
		}()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("workflow did not wait", <-done)
		}
		if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Continue: turn.Run, Script: agyAgentScript}); p != nil {
			t.Fatal("unchanged replay", p)
		}
		if err := r.st.CloseProviderRoute(r.ctx, next, r.now()); err != nil {
			t.Fatal(err)
		}
		if err := r.st.ProviderRuntimeStopped(r.ctx, old, r.now()); err != nil {
			t.Fatal(err)
		}
		if err := r.st.ProviderRuntimeStarting(r.ctx, next, r.now()); err != nil {
			t.Fatal(err)
		}
		if err := r.st.PublishProviderActivation(r.ctx, next, r.now()); err != nil {
			t.Fatal(err)
		}
		if p := <-done; p != nil {
			t.Fatal(p)
		}
		if got := r.status(turn.Run); got.Run.Version != 2 {
			t.Fatal(got)
		}
	})
}

func TestRefreshBlocksUnboundAgentsWithEvidenceOfDispatch(t *testing.T) {
	for name, mutation := range map[string]string{
		"legacy":     "DELETE FROM agent_grants WHERE agent=?",
		"digest":     "UPDATE agents SET dispatch_digest=zeroblob(32) WHERE id=?",
		"transcript": "UPDATE agents SET transcript='worker.jsonl' WHERE id=?",
	} {
		t.Run(name, func(t *testing.T) {
			r, old, turn := agyAgentRig(t)
			r.exec(mutation, turn.ID)
			target := private.AccountBinding{Account: contract.Account{ID: old.Account, Provider: old.Provider}}
			if _, _, err := r.st.BeginProviderRefresh(r.ctx, target, 0, &store.RefreshPlan{}, r.now()); err != store.ErrRefreshBusy {
				t.Fatalf("refresh with unknown binding: %v", err)
			}
		})
	}
}
