package engine

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

type lostLinkHost struct {
	err error
}

func (h *lostLinkHost) Serve(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return h.err
}

func (h *lostLinkHost) Resume(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return h.err
}

func (h *lostLinkHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

func TestLostRuntimeSelfHealsOncePerGeneration(t *testing.T) {
	for _, kind := range []string{"pig", "agy"} {
		t.Run(kind, func(t *testing.T) {
			r, agyID, _ := newAgyGateRig(t)
			s, ctx := r.actions.service, r.ctx
			sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
			account := contract.AccountID("a")
			provider := contract.ProviderAnthropic
			sessionID := contract.SessionID("s1")
			if kind == "agy" {
				account = agyID
				provider = contract.ProviderAgy
				sessionID = "s4"
			}
			if _, p := r.activate(account); p != nil {
				t.Fatal(p)
			}
			if kind == "agy" {
				sqlExec(t, r.st, "UPDATE boxes SET state='ready', harness='' WHERE id='b4'")
			}
			snap, err := r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			gen1 := snap.Providers[provider].Activation
			if !snap.Providers[provider].Serving() || gen1.Account != account {
				t.Fatalf("initial activation = %+v", snap.Providers[provider])
			}

			// Trigger ErrRuntimeLost through the real runtimeTarget link path twice for gen1.
			s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler {
				return http.NotFoundHandler()
			})
			boxID := r.sessions[sessionID].Box
			if err := r.st.NoteBoxHello(ctx, boxID, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := r.st.Post(ctx, contract.Event{ID: "wake", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: time.Now(), Body: contract.PostCreated{Text: "wake"}}, []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: sessionID}, Surface: contract.SurfaceSession, Wake: true, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}}); err != nil {
				t.Fatal(err)
			}
			startEv, err := s.engineEvent("r", contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(ctx, sessionID, "t1", startEv, false, false, "")
			if err != nil || d.Conversation.Activation != gen1 {
				t.Fatalf("dispatch = %+v (err=%v), want activation %+v", d, err, gen1)
			}
			r.runtimes.mu.Lock()
			r.runtimes.calls = nil
			r.runtimes.started = nil
			r.runtimes.mu.Unlock()

			target := s.runtimeTarget(r.sessions[sessionID], "", d.Conversation)
			if err := target.serve(ctx, nil); !errors.Is(err, providerhost.ErrRuntimeLost) {
				t.Fatalf("first serve = %v, want ErrRuntimeLost", err)
			}
			// Second ErrRuntimeLost for the same generation must be deduplicated.
			s.providerGate.RecoverLostRuntime(gen1)
			s.providerGate.healWG.Wait()

			snap, err = r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row2 := snap.Providers[provider]
			if !row2.Serving() || row2.Account != account || row2.Generation <= gen1.Generation {
				t.Fatalf("after first self-heal = %+v (was gen %d)", row2, gen1.Generation)
			}
			r.runtimes.mu.Lock()
			startedCount := len(r.runtimes.started)
			calls := append([]string(nil), r.runtimes.calls...)
			r.runtimes.mu.Unlock()
			if startedCount != 1 {
				t.Fatalf("expected exactly 1 restart for gen1, got %d (%v)", startedCount, calls)
			}

			// A later ErrRuntimeLost on gen2 self-heals to gen3.
			s.providerGate.RecoverLostRuntime(row2.Activation)
			s.providerGate.healWG.Wait()
			snap, err = r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row3 := snap.Providers[provider]
			if !row3.Serving() || row3.Account != account || row3.Generation <= row2.Generation {
				t.Fatalf("after second self-heal = %+v (was gen %d)", row3, row2.Generation)
			}
		})
	}
}

func TestLostRuntimeFailedRecoveryDoesNotLoop(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAnthropic].Activation

	r.runtimes.mu.Lock()
	r.runtimes.started = nil
	r.runtimes.failStart = true
	r.runtimes.mu.Unlock()

	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()
	// Calling again for the same generation must not retry.
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()

	r.runtimes.mu.Lock()
	attempts := len(r.runtimes.started)
	r.runtimes.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("unexpected started count %d", attempts)
	}
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; row.State != contract.ProviderHeld {
		t.Fatalf("failed recovery state = %q, want held", row.State)
	}
}

func TestLostRuntimeDoesNotOverrideNewerOrHeldActivation(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAnthropic].Activation
	if _, p := r.activate("b"); p != nil {
		t.Fatal(p)
	}
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen2 := snap.Providers[contract.ProviderAnthropic].Activation

	r.runtimes.mu.Lock()
	r.runtimes.calls = nil
	r.runtimes.mu.Unlock()

	// Stale ErrRuntimeLost for gen1 must not disturb active gen2.
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()

	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; !row.Serving() || row.Activation != gen2 {
		t.Fatalf("stale recovery disturbed gen2: %+v", row)
	}
	r.runtimes.mu.Lock()
	calls := len(r.runtimes.calls)
	r.runtimes.mu.Unlock()
	if calls != 0 {
		t.Fatalf("stale recovery invoked runtime: %v", r.runtimes.calls)
	}

	// Held gen2 must not be recovered automatically.
	storetest.Hold(t, r.st, gen2)
	if _, _, err := r.st.BeginLostRuntimeSwitch(ctx, gen2, s.now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatalf("BeginLostRuntimeSwitch on held = %v, want ErrAdmissionStale", err)
	}
	s.providerGate.RecoverLostRuntime(gen2)
	s.providerGate.healWG.Wait()
	r.runtimes.mu.Lock()
	calls = len(r.runtimes.calls)
	r.runtimes.mu.Unlock()
	if calls != 0 {
		t.Fatalf("held recovery invoked runtime: %v", r.runtimes.calls)
	}
}
