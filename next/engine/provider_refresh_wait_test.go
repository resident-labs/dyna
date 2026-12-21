package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

func refreshPair(t *testing.T) (*gateRig, *refreshRuntimes, contract.AccountsRefreshRequest) {
	t.Helper()
	r, f, req := refreshRig(t)
	// Make glm-5.3 unambiguous, leaving two active providers.
	sqlExec(t, r.st, `DELETE FROM accounts WHERE id='o'`)
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	f.calls = nil
	for _, id := range []contract.BoxID{"b1", "b2", "b3"} {
		if err := r.st.NoteBoxHello(r.ctx, id, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "ws", Conversations: true}, ""); err != nil {
			t.Fatal(err)
		}
	}
	return r, f, req
}

func (r *gateRig) dispatchRefresh(id contract.SessionID, turn contract.TurnID, replay bool, live string) store.SessionDispatch {
	r.t.Helper()
	s := r.actions.service
	event, err := s.engineEvent(r.sessions[id].Room, contract.TurnStarted{})
	if err != nil {
		r.t.Fatal(err)
	}
	d, err := s.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), id, turn, event, replay, false, live)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func TestRefreshWaitQueuesOnlyNewInputsOnItsProvider(t *testing.T) {
	for _, outcome := range []contract.TurnOutcome{contract.TurnCompleted, contract.TurnStopped} {
		t.Run(string(outcome), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, f, req := refreshPair(t)
				a := r.actions
				s := a.service
				old := f.names[contract.ProviderAnthropic]
				r.postForDispatch("first")
				first := r.dispatchRefresh("s1", "first", false, "")
				if first.Turn != "first" || len(first.Inputs) != 1 {
					t.Fatal(first)
				}
				preview, p := a.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: "a"})
				if p != nil || !preview.Busy || preview.Generation != old.Generation || preview.Account != "a" {
					t.Fatal(preview, p)
				}
				req.Wait = "60m"
				done := make(chan *contract.Error, 1)
				go func() { _, p := a.AccountsRefresh(r.ctx, owner, req); done <- p }()
				synctest.Wait()
				if len(done) != 0 || len(f.calls) != 0 {
					t.Fatal("replaced a running turn")
				}
				if _, p := a.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrConflict {
					t.Fatal("two idle waits", p)
				}
				// A reconnect may only take the original input and continue using
				// the original model. Even an owner steer must wait for release.
				r.postForDispatch("second")
				if d := r.dispatchRefresh("s1", "rejoin", true, ""); d.Turn != "first" || len(d.Inputs) != 1 || d.Inputs[0].Seq != first.Inputs[0].Seq {
					t.Fatal(d)
				}
				if _, p := r.grant("s1", &old, "claude-opus"); p != nil {
					t.Fatal(p)
				}
				binding := private.Conversation{Session: "s1", Room: "r", Workspace: first.Conversation.Workspace, Generation: first.Conversation.Generation, Activation: old, Model: first.Conversation.Model}
				if _, err := r.st.ClaimWorker(r.ctx, binding, first.Turn); err != nil {
					t.Fatal(err)
				}
				if err := r.st.RuntimeDeliveryDone(r.ctx, binding, first.Turn, first.Inputs[0].Seq); err != nil {
					t.Fatal(err)
				}
				wakeSession(t, s, r.ctx, "other", "s2")
				wakeSession(t, s, r.ctx, "r", "s3")
				if d := r.dispatchRefresh("s2", "queued", false, ""); d.Turn != "" || len(d.Inputs) != 0 {
					t.Fatal(d)
				}
				if d := r.dispatchRefresh("s3", "other", false, ""); d.Turn != "other" || d.Conversation.Activation.Provider != contract.ProviderZAI {
					t.Fatal(d)
				}
				if outcome == contract.TurnStopped {
					if stopped, p := s.SessionStop(r.ctx, owner, contract.SessionStopRequest{Session: "s1"}); p != nil || !stopped.Stopping {
						t.Fatal(stopped, p)
					}
					if id, err := r.st.StopRequested(r.ctx, "s1"); err != nil || id != "first" {
						t.Fatal(id, err)
					}
				}
				end, err := s.engineEvent("r", contract.TurnEnded{Session: "s1", Turn: first.Turn, Outcome: outcome})
				if err != nil {
					t.Fatal(err)
				}
				if err := r.st.EndTurn(r.ctx, "s1", contract.TurnOutputRequest{Turn: first.Turn, Outcome: outcome}, end); err != nil {
					t.Fatal(err)
				}
				if p := <-done; p != nil || !slices.Equal(f.calls, []string{"stop a", "start a"}) {
					t.Fatal(p, f.calls)
				}
				next := f.names[old.Provider]
				if d := r.dispatchRefresh("s1", "next", false, ""); d.Turn != "next" || len(d.Inputs) != 1 || d.Conversation.Generation != binding.Generation || d.Conversation.Activation != next || next == old {
					t.Fatal(d)
				}
				if d := r.dispatchRefresh("s2", "queued", false, ""); d.Turn != "queued" || len(d.Inputs) != 1 || d.Conversation.Activation != next {
					t.Fatal(d)
				}
			})
		})
	}
}

func TestRefreshWaitReleasesBeforeCommit(t *testing.T) {
	for _, reason := range []string{"timeout", "disconnect", "shutdown", "stale"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, f, req := refreshRig(t)
				a := r.actions
				old := f.names[contract.ProviderAnthropic]
				engine, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				a.service.runtime.ctx = engine
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if err := r.st.NoteBoxHello(r.ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "ws", Conversations: true}, ""); err != nil {
					t.Fatal(err)
				}
				r.postForDispatch("owner")
				flight, finish := a.flights.start(r.ctx, old.Provider)
				defer finish()
				woke := false
				r.st.SetWake(func(ids []contract.SessionID, _ []contract.Event) { woke = woke || slices.Contains(ids, "s1") })
				req.Wait = "1s"
				done := make(chan *contract.Error, 1)
				go func() { _, p := a.AccountsRefresh(ctx, owner, req); done <- p }()
				synctest.Wait()
				if len(done) != 0 {
					t.Fatal("did not wait", <-done)
				}
				switch reason {
				case "disconnect":
					cancel()
				case "shutdown":
					shutdown()
				case "stale":
					sqlExec(t, r.st, `UPDATE provider_activations SET generation=generation+1,live_generation=live_generation+1`)
				}
				p := <-done
				if p == nil || reason == "timeout" && !strings.Contains(p.Message, "timed out") || reason == "stale" && p.Message != store.ErrRefreshStale.Error() {
					t.Fatal(p)
				}
				if !woke || flight.Err() != nil || len(f.calls) != 0 || len(f.revoked) != 0 || rows(t, r.st, "SELECT count(*) FROM provider_refreshes") != 0 {
					t.Fatal(woke, flight.Err(), f.calls)
				}
				if reason != "stale" && r.admit("s1").Activation != old {
					t.Fatal("changed activation")
				}
				start, err := a.service.engineEvent("r", contract.TurnStarted{})
				if err != nil {
					t.Fatal(err)
				}
				d, err := a.service.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", "queued", start, false, false, "")
				if err != nil || d.Turn != "queued" || len(d.Inputs) != 1 {
					t.Fatal(d, err)
				}
			})
		})
	}
}

func TestRefreshWaitAgentDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, old, turn := agyAgentRig(t)
		a := r.s.providerGate
		r.s.SetLayout(box.Layout{Data: t.TempDir(), HostData: t.TempDir()})
		writeFile(t, r.s.layout.HostAgyToken(string(old.Account)), "fixture")
		r.s.runtime.ctx = t.Context()
		f := &fakeRuntimes{names: map[contract.AccountProvider]private.Activation{old.Provider: old}}
		a.SetProviderRuntimes(f, contract.HarnessAgy)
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
		if _, err := r.st.ClaimWorker(r.ctx, binding, first.Turn); err != nil {
			t.Fatal(err)
		}
		done := make(chan *contract.Error, 1)
		go func() {
			_, p := a.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: old.Account, Generation: old.Generation, Confirm: true, Wait: "5m"})
			done <- p
		}()
		synctest.Wait()
		if len(done) != 0 || len(f.calls) != 0 {
			t.Fatal("replaced dispatched agent")
		}
		if att, err := r.st.AgentAttempt(r.ctx, session.ID, req); err != nil || !att.Dispatched || att.Conversation.Activation != old {
			t.Fatal(att, err)
		}
		r.joinAgentCompute(r.ctx, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted}, "ws")
		r.nodeEnd(turn.Run, turn.Node, contract.Workflow2NodeDone, `"ok"`)
		req.Turn.Node = "again"
		req.Turn.ID = r.nodeStart(turn.Run, req.Turn.Node, contract.Workflow2Agent, func(n *contract.Workflow2NodeStartRequest) {
			n.Name, n.Profile = turn.Name, turn.Profile.Name
			n.Grant = &contract.Workflow2AgentGrant{Cwd: turn.Dir, ReadOnly: true}
		}).Agent
		var next store.Conversation
		admitted := make(chan *contract.Error, 1)
		go func() {
			var p *contract.Error
			next, p = r.s.admitAgent(r.ctx, session, req, "unexpected")
			admitted <- p
		}()
		synctest.Wait()
		if att, err := r.st.AgentAttempt(r.ctx, session.ID, req); err != nil || att.Dispatched || len(admitted) != 0 {
			t.Fatal(att, err)
		}
		if p := <-done; p != nil {
			t.Fatal(p)
		}
		if p := <-admitted; p != nil || next.Activation == old || next.Generation != first.Generation || next.Recovery != "" {
			t.Fatal(next, p)
		}
	})
}

func TestRefreshWaitPreflight(t *testing.T) {
	for _, reason := range []string{"expired", "unsafe", "late grant", "deadline"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, f, req := agyRefreshRig(t)
				a := r.actions
				old := f.names[contract.ProviderAgy]
				seedRefreshWorkers(t, r, old)
				req.Wait = "5m"
				checks := 0
				f.check = func(workers []private.RefreshWorker) ([]private.RefreshWorker, error) {
					checks++
					switch reason {
					case "expired":
						return workers[:1], nil
					case "unsafe":
						return nil, providerhost.ErrRefreshUnsafe
					case "late grant":
						if checks == 1 {
							_, finish := a.flights.start(r.ctx, old.Provider)
							time.AfterFunc(time.Second, finish)
						}
					case "deadline":
						time.Sleep(6 * time.Minute)
						// Even if a host check ignores cancellation, dispatch
						// must already be open again when the deadline passes.
						release := r.st.DeferRefreshDispatch(old)
						if release == nil {
							t.Fatal("preflight extended the quiet window")
						}
						release()
					}
					return workers, nil
				}
				out, p := a.AccountsRefresh(r.ctx, owner, req)
				if reason == "unsafe" || reason == "deadline" {
					if p == nil || len(f.calls) != 0 || rows(t, r.st, `SELECT count(*) FROM provider_refreshes`) != 0 {
						t.Fatal(out, p, f.calls)
					}
					return
				}
				if p != nil || out.Generation <= old.Generation || reason == "expired" && (out.Unavailable != 1 || len(f.restored) != 1) || reason == "late grant" && checks != 2 {
					t.Fatal(out, p, checks, f.calls)
				}
			})
		})
	}
}

func TestRefreshWaitRequiresConfirmedPreservation(t *testing.T) {
	r, f, req := refreshRig(t)
	for _, wait := range []contract.Duration{"0", "-1s", "bogus", "60m1s"} {
		req.Wait = wait
		if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrInvalid {
			t.Fatal(wait, p)
		}
	}
	req.Wait = "5m"
	req.Recreate = true
	if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrInvalid {
		t.Fatal(p)
	}
	if _, p := r.actions.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: req.Account, Wait: "5m"}); p == nil || p.Code != contract.ErrInvalid || len(f.calls) != 0 {
		t.Fatal(p, f.calls)
	}
}

func TestRefreshWaitKeepsPrivateHandoff(t *testing.T) {
	for _, provider := range []contract.AccountProvider{contract.ProviderAnthropic, contract.ProviderZAI} {
		for _, when := range []string{"answered", "late answer", "cancel", "timeout"} {
			t.Run(string(provider)+"/"+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, f, _ := refreshPair(t)
					s := r.actions.service
					r.postForDispatch("initial")
					old := r.dispatchRefresh("s1", "old", false, "")
					endTurn(t, s, r.ctx, "s1", old.Turn)
					ask := func() {
						t.Helper()
						updated := contract.Profile{Name: "opus", Model: "glm-5.3", Provider: contract.ModelProviderOpenAI, AllowedModels: []string{"glm-5.3"}, Thinking: contract.ThinkingLow}
						if _, p := s.ProfileSet(r.ctx, owner, contract.ProfileSetRequest{Profile: updated}); p != nil {
							t.Fatal(p)
						}
						if rows(t, r.st, `SELECT COUNT(*) FROM deliveries WHERE to_id='s1' AND state='pending'`) != 0 {
							t.Fatal("expected a profile edit without a delivery")
						}
						// A profile edit may be the only wake before the old link
						// parks. Its very first dispatch must claim the handoff.
						if d := r.dispatchRefresh("s1", "summary", false, old.Conversation.Generation); d.Ask == nil || d.Ask.Request != "summary" || d.Turn != "" {
							t.Fatalf("missed profile-only wake: %+v", d)
						}
					}
					answer := func() {
						t.Helper()
						if err := r.st.FinishHandoff(r.ctx, "s1", contract.HandoffResultRequest{Generation: old.Conversation.Generation, Request: "summary", Summary: "preserve this progress"}, time.Now()); err != nil {
							t.Fatal(err)
						}
					}
					if when == "answered" || when == "late answer" {
						ask()
						r.postForDispatch("queued")
					}
					if when == "answered" {
						answer()
					}
					// Another model call keeps the window open but must not
					// hide a protected answer until the operator's deadline.
					_, finish := r.actions.flights.start(r.ctx, provider)
					defer finish()
					source := f.names[provider]
					req := contract.AccountsRefreshRequest{Account: source.Account, Generation: source.Generation, Confirm: true, Wait: "1s"}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan *contract.Error, 1)
					go func() { _, p := r.actions.AccountsRefresh(ctx, owner, req); done <- p }()
					synctest.Wait()
					switch when {
					case "late answer":
						if len(done) != 0 {
							t.Fatal("did not wait for the request", <-done)
						}
						answer()
						if provider == contract.ProviderZAI {
							if d := r.dispatchRefresh("s1", "blocked", false, old.Conversation.Generation); d.Turn != "" || len(d.Inputs) != 0 {
								t.Fatal(d)
							}
						}
					case "timeout", "cancel":
						ask()
						finish() // The pending handoff alone must keep refresh from starting.
						if when == "cancel" {
							cancel()
						}
					}
					p := <-done
					if p == nil || len(f.calls) != 0 {
						t.Fatal(p, f.calls)
					}
					switch when {
					case "answered", "late answer":
						if p.Code != contract.ErrConflict || !strings.Contains(p.Message, "handoff") {
							t.Fatal(p)
						}
					case "timeout", "cancel":
						if when == "timeout" && !strings.Contains(p.Message, "timed out") {
							t.Fatal(p)
						}
						answer()
						r.postForDispatch("queued")
					}
					if d := r.dispatchRefresh("s1", "next", false, old.Conversation.Generation); d.Turn != "next" || len(d.Inputs) != 1 || d.Conversation.Summary != "preserve this progress" {
						t.Fatal(d)
					}
				})
			})
		}
	}
}
